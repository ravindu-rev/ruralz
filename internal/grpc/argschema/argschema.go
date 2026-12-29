// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package argschema describes the requests of a google.api.http rule in JSON Schema. [Of]
// says them as one JSON object: the arguments of a tool whose Route transcodes HTTP to gRPC
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"). The object has a member for each
// parameter of the Route's path, and one for each field of the request message that the
// rest of a request sets. [Types.Parts] says each part of them on its own: the parameters
// and the body of an operation in the export of a Bundle
// (docs/reference/01-cli-and-api-surface.md "Exports of gRPC methods").
//
// A field of the body has the JSON form of its type
// (https://protobuf.dev/programming-guides/json/). A field beside the body is a parameter
// of the query, which holds one text: a scalar, a list of scalars, a message that is one
// text in JSON, or an object of such fields.
package argschema

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// MaxBytes is how many bytes the JSON text of a schema has at the most: what a Node
// compiles of one (docs/architecture/02-configuration-model.md "Policy").
const MaxBytes = 256 << 10

// maxInline is how many messages stand inside one another in a schema. The next one
// becomes a definition, so no schema nests deeper than a Bundle may.
const maxInline = 16

// writeOwn is the hint for a request that only its owner can describe.
const writeOwn = "write the tool's inputSchema"

// Error says why the requests of a rule have no schema.
type Error struct {
	// Msg is the sentence, in lower case and without a period.
	Msg string
	// Hint says what to do about it, or is "".
	Hint string
}

// Error returns the sentence.
func (e *Error) Error() string { return e.Msg }

// Object reports whether an object can be the body of the requests of b with an HTTP
// method. It cannot where the whole message is the body and is a text or a list in JSON.
func Object(b *httprule.Binding, method string) bool {
	if b.Body() != httprule.BodyAll || httprule.Bodyless(method) {
		return true
	}
	switch b.Method().Input().WellKnown() {
	case descriptor.Timestamp, descriptor.Duration, descriptor.FieldMask, descriptor.ListValue, descriptor.Wrapper:
		return false
	default:
		return true
	}
}

// Of returns the schema of the arguments that make the requests of the rule b, those with
// an HTTP method and a path with the segments path, as a decoded JSON Schema document,
// and how many bytes its JSON text has: [MaxBytes] for a text that would have more. The
// caller owns the document.
//
//   - Each parameter of the path is a required member of its name. It has the type of the
//     field that a variable of the rule binds to its segment alone, else that of a string.
//   - A field that the path binds has no other member, and neither have the others of its
//     oneof, since the path sets it.
//   - A field that no request can set has none: that of the body where the HTTP method has
//     no body, and in a query a map, a list of messages and what consists of them.
//   - An extension has none: its name in brackets is no name for an argument.
//   - Any other field has its JSON name, or the name of the .proto file where a query does
//     not read the JSON name as that of one field ([message.OneField]). So no name has a
//     point.
//
// A message type that several fields have is a definition that they refer to. The error is
// an [*Error] for a body that is a google.api.HttpBody or that [Object] refuses, for a
// parameter that has the name of another member, for a field that the path binds very deep
// inside the message, and for a schema past [MaxBytes].
func Of(b *httprule.Binding, method string, path []routematch.Segment) (doc map[string]any, bytes int, err error) {
	w := &writer{left: MaxBytes, body: inBody, types: map[use]*definition{}}
	if httprule.Bodyless(method) {
		w.body = unset
	}
	d := &definition{w: w}
	if err := d.arguments(b, method); err != nil {
		return nil, 0, err
	}
	if err := d.parameters(b, path); err != nil {
		return nil, 0, err
	}
	if w.left >= 0 {
		defs := map[string]any{}
		if d.settle(defs, 0); len(defs) > 0 {
			d.schema["$defs"] = defs
		}
		text, err := json.Marshal(d.schema)
		if err != nil {
			return nil, 0, fmt.Errorf("argschema: %w", err)
		}
		if len(text) <= MaxBytes {
			return d.schema, len(text), nil
		}
	}
	return nil, MaxBytes, &Error{Msg: fmt.Sprintf("the schema of its request message has more than %d bytes", MaxBytes), Hint: writeOwn}
}

// form says where a request has the value of a field.
type form uint8

const (
	// unset is nowhere.
	unset form = iota
	// inBody is a JSON body.
	inBody
	// inQuery is the query.
	inQuery
)

// use is a message type in one form.
type use struct {
	message *descriptor.Message
	in      form
}

// writer writes one schema, or those of the [Parts] of a rule.
type writer struct {
	// left is how many bytes the schema may still have, by the least that its members
	// take. Nothing is written once it is below 0.
	left int
	// body is the form of a field that is the body.
	body form
	// types are the message types that fields refer to. It is nil for a schema whose types
	// stand in a [Types]: ref is then what a reference has before the name of a type, and
	// refers are the types that the schema refers to.
	types  map[use]*definition
	ref    string
	refers []named
}

// member counts a member of a name.
func (w *writer) member(name string) {
	w.left -= len(name) + len(`"":{"type":"null"},`)
}

// definition is the schema of a message type, or that of the arguments as a whole.
type definition struct {
	w *writer
	// name is the key of the definition, "" for the arguments, and ref the reference
	// to it.
	name, ref string
	schema    map[string]any
	// places are the schemas in it that stand for other types.
	places []place
	// uses counts the places that stand for it, and open is set while it is written.
	uses int
	open bool
}

// place is the schema of a field whose message type is of. It is empty until
// [definition.settle].
type place struct {
	schema map[string]any
	of     *definition
}

// settle fills the places of d, which stands inside depth messages. A type that has one
// place stands there itself, where a reader finds it easiest. A type of several places,
// or deep inside others, becomes one of defs.
func (d *definition) settle(defs map[string]any, depth int) {
	for _, p := range d.places {
		if p.of.uses == 1 && depth < maxInline {
			maps.Copy(p.schema, p.of.schema)
			p.of.settle(defs, depth+1)
			continue
		}
		p.schema["$ref"] = p.of.ref
		if _, ok := defs[p.of.name]; !ok {
			defs[p.of.name] = p.of.schema
			p.of.settle(defs, 0)
		}
	}
}

// arguments writes the members for the fields of the request message of b.
func (d *definition) arguments(b *httprule.Binding, method string) error {
	m, body := b.Method().Input(), b.BodyField()
	set, err := boundBy(b)
	switch {
	case err != nil:
		return err
	case !Object(b, method):
		return &Error{Msg: "its body is a " + m.Name() + ", which is no object in JSON"}
	case b.Body() != httprule.BodyAll:
		if body != nil && d.w.body == inBody && !body.Repeated() && isContent(body.Message()) {
			return errContent()
		}
		d.schema = d.message(m, inQuery, set, body)
	case d.w.body == unset:
		// Neither a body nor the query sets a field.
		d.schema = object(nil, nil)
	case isContent(m):
		return errContent()
	default:
		if d.schema = free(m); d.schema == nil {
			d.schema = d.message(m, inBody, set, nil)
		}
		d.schema["type"] = "object"
	}
	return nil
}

// isContent reports whether m, or nil, is a google.api.HttpBody, whose content is the body.
func isContent(m *descriptor.Message) bool {
	return m != nil && m.WellKnown() == descriptor.HTTPBody
}

// errContent returns the error of a body that is no JSON.
func errContent() error {
	return &Error{Msg: "its body is a google.api.HttpBody, which takes any content", Hint: writeOwn}
}

// parameters adds a member for each parameter of the path.
func (d *definition) parameters(b *httprule.Binding, path []routematch.Segment) error {
	properties, _ := d.schema["properties"].(map[string]any)
	if properties == nil {
		properties = map[string]any{}
	}
	var names []any
	for i, s := range path {
		if s.Param == "" {
			continue
		}
		if _, taken := properties[s.Param]; taken {
			return &Error{
				Msg:  "a field of its request message is named like the capture " + descriptor.Quote(s.Param) + " of match.path, which does not set it",
				Hint: "give the capture another name, or " + writeOwn,
			}
		}
		d.w.member(s.Param)
		properties[s.Param] = d.segment(b, i)
		names = append(names, s.Param)
	}
	if len(names) > 0 {
		required, _ := d.schema["required"].([]any)
		d.schema["properties"], d.schema["required"] = properties, append(names, required...)
	}
	return nil
}

// segment returns the schema of what stands for segment i of the path.
func (d *definition) segment(b *httprule.Binding, i int) map[string]any {
	variables := b.Template().Variables()
	for n := range variables {
		if first, _ := variables[n].Span(); first == i && !variables[n].Multi() {
			fields := b.Fields(n)
			return d.value(fields[len(fields)-1], inQuery)
		}
	}
	return map[string]any{"type": "string"}
}

// bound are the fields of a message that the path of a request sets: a message with those
// inside it, and any other with nil.
type bound map[*descriptor.Field]bound

// boundBy returns the fields that the path of b binds.
func boundBy(b *httprule.Binding) (bound, error) {
	all := bound{}
	for i := range b.Template().Variables() {
		at, fields := all, b.Fields(i)
		if len(fields) > maxInline {
			return nil, &Error{Msg: fmt.Sprintf("its path binds a field more than %d messages deep", maxInline), Hint: writeOwn}
		}
		last := len(fields) - 1
		for _, f := range fields[:last] {
			if at[f] == nil {
				at[f] = bound{}
			}
			at = at[f]
		}
		at[fields[last]] = nil
	}
	return all, nil
}

// message returns the schema of the message m without what the path sets of it. body is
// the field of m that is the body of the request, or nil. The schema of a type is nil when
// a query sets nothing of it.
func (d *definition) message(m *descriptor.Message, in form, set bound, body *descriptor.Field) map[string]any {
	d.w.left -= len(`{"type":"object","additionalProperties":false}`)
	taken := map[int]bool{}
	for f := range set {
		taken[f.Oneof()] = f.Oneof() >= 0
	}
	properties, oneofs := map[string]any{}, map[int][]string{}
	var required []any
	for f := range m.Fields() {
		if d.w.left < 0 {
			break
		}
		as := in
		if f == body {
			as = d.w.body
		}
		inner, inPath := set[f]
		name, needed := nameOf(m, f, as), f.Required()
		var s map[string]any
		switch {
		case name == "", inPath && inner == nil, !inPath && taken[f.Oneof()]:
			continue
		case !inPath:
			if s = d.field(f, as); s == nil {
				continue
			}
		case as == inBody && !byFields(f.Message()):
			continue
		default:
			// The path sets the message, so it is there without a member too.
			if s = d.message(f.Message(), as, inner, nil); s["properties"] == nil {
				continue
			}
			needed = s["required"] != nil
		}
		d.w.member(name)
		properties[name] = s
		if needed {
			required = append(required, name)
		}
		if f.Oneof() >= 0 {
			oneofs[f.Oneof()] = append(oneofs[f.Oneof()], name)
		}
	}
	if in == inQuery && len(properties) == 0 && d.name != "" {
		return nil
	}
	s := object(properties, required)
	if say := choices(oneofs); say != "" {
		d.w.left -= len(say)
		s["description"] = say
	}
	return s
}

// nameOf returns the name of the member for the field f of m, or "" for a field that has
// none. It is the first of its two names that a query reads as that of one field, and that
// is no name of another field. A body takes both names.
func nameOf(m *descriptor.Message, f *descriptor.Field, in form) string {
	if in == unset || f.Extension() {
		return ""
	}
	for _, name := range [...]string{f.JSONName(), f.Name()} {
		if message.OneField(name) && m.ByJSON([]byte(name)) == f {
			return name
		}
	}
	return ""
}

// choices says of which members an object has one at the most: those of each oneof, by
// its number, that has several.
func choices(oneofs map[int][]string) string {
	var say []string
	for _, i := range slices.Sorted(maps.Keys(oneofs)) {
		if names := oneofs[i]; len(names) > 1 {
			say = append(say, "At most one of "+strings.Join(names, ", ")+" may be set.")
		}
	}
	return strings.Join(say, " ")
}

// object returns the schema of an object with these members and no other.
func object(properties map[string]any, required []any) map[string]any {
	s := map[string]any{"type": "object", "additionalProperties": false}
	if len(properties) > 0 {
		s["properties"] = properties
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// field returns the schema of what a field holds: its value, a list or a map. It is nil
// for one that no parameter of a query sets.
func (d *definition) field(f *descriptor.Field, in form) map[string]any {
	switch {
	case f.Repeated() && f.IsMessage() && in == inQuery:
		return nil
	case f.Map():
		s := map[string]any{"type": "object", "additionalProperties": d.value(f.MapValue(), in)}
		if names := keys(f.MapKey().Kind()); names != nil {
			s["propertyNames"] = names
		}
		return s
	case f.Repeated():
		return map[string]any{"type": "array", "items": d.value(f, in)}
	default:
		return d.value(f, in)
	}
}

// keys returns the schema of the names of a map whose keys have a kind, or nil for
// strings.
func keys(k protoreflect.Kind) map[string]any {
	switch {
	case k == protoreflect.StringKind:
		return nil
	case k == protoreflect.BoolKind:
		return map[string]any{"enum": []any{"true", "false"}}
	case signed(k):
		return map[string]any{"pattern": "^(0|-?[1-9][0-9]*)$"}
	default:
		return map[string]any{"pattern": "^(0|[1-9][0-9]*)$"}
	}
}

// signed reports whether an integer kind has negative values.
func signed(k protoreflect.Kind) bool {
	switch k {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return true
	default:
		return false
	}
}

// value returns the schema of one value of f, or nil for a message of which a query sets
// nothing.
func (d *definition) value(f *descriptor.Field, in form) map[string]any {
	switch k := f.Kind(); k {
	case protoreflect.StringKind:
		return map[string]any{"type": "string"}
	case protoreflect.BytesKind:
		return map[string]any{"type": "string", "contentEncoding": "base64"}
	case protoreflect.BoolKind:
		return map[string]any{"type": "boolean"}
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return map[string]any{"type": "number"}
	case protoreflect.EnumKind:
		return d.enum(f.Enum(), in)
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return d.typed(f.Message(), in)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return map[string]any{"type": "integer", "minimum": json.Number("-2147483648"), "maximum": json.Number("2147483647")}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return map[string]any{"type": "integer", "minimum": json.Number("0"), "maximum": json.Number("4294967295")}
	default:
		// A number of 64 bits may have more digits than a client keeps, and is a string then.
		s := map[string]any{"type": []any{"integer", "string"}, "pattern": "^-?[0-9]+$"}
		if !signed(k) {
			s["pattern"], s["minimum"] = "^[0-9]+$", json.Number("0")
		}
		return s
	}
}

// enum returns the schema of a value of e: its name.
func (d *definition) enum(e *descriptor.Enum, in form) map[string]any {
	switch {
	case e.Null() && in == inBody:
		return map[string]any{"type": "null"}
	case d.w.types == nil:
		return d.w.reference(e)
	}
	if d.w.left -= e.Numbers(); d.w.left < 0 {
		return map[string]any{}
	}
	return d.w.names(e)
}

// names returns the schema of the names of e.
func (w *writer) names(e *descriptor.Enum) map[string]any {
	names := e.ValueNames()
	values := make([]any, len(names))
	for i, name := range names {
		w.left -= len(name) + len(`""`)
		values[i] = name
	}
	return map[string]any{"type": "string", "enum": values}
}

// typed returns the schema of a value of the message type m, or nil for one of which a
// query sets nothing.
func (d *definition) typed(m *descriptor.Message, in form) map[string]any {
	switch m.WellKnown() {
	case descriptor.Timestamp:
		return map[string]any{"type": "string", "format": "date-time"}
	case descriptor.Duration:
		return map[string]any{"type": "string", "pattern": `^-?[0-9]+(\.[0-9]{1,9})?s$`, "description": "A time in seconds, such as 1.5s."}
	case descriptor.FieldMask:
		return map[string]any{"type": "string", "description": "Names of fields, such as user.displayName, separated by commas."}
	case descriptor.Wrapper:
		return d.value(m.ByNumber(1), in)
	default:
	}
	if in == inBody && !byFields(m) {
		return free(m)
	}
	return d.refer(m, in)
}

// byFields reports whether the JSON form of m is an object of its fields.
func byFields(m *descriptor.Message) bool {
	return m.WellKnown() == descriptor.NotWellKnown || m.WellKnown() == descriptor.HTTPBody
}

// free returns the schema of a message type that holds any JSON of a kind, or nil for
// another one.
func free(m *descriptor.Message) map[string]any {
	switch m.WellKnown() {
	case descriptor.Any:
		return map[string]any{
			"type": "object", "required": []any{"@type"},
			"properties": map[string]any{"@type": map[string]any{
				"type": "string", "description": "The type of the message, such as type.googleapis.com/google.protobuf.Duration.",
			}},
		}
	case descriptor.Struct:
		return map[string]any{"type": "object"}
	case descriptor.ListValue:
		return map[string]any{"type": "array"}
	case descriptor.Value:
		return map[string]any{}
	default:
		return nil
	}
}

// refer returns the schema of a value of the message type m, which [definition.settle]
// fills, or nil for one of which a query sets nothing.
func (d *definition) refer(m *descriptor.Message, in form) map[string]any {
	if d.w.types == nil {
		return d.w.reference(m)
	}
	u := use{message: m, in: in}
	t := d.w.types[u]
	if t == nil {
		t = &definition{w: d.w, name: m.Name(), open: true}
		if in == inQuery {
			t.name += "-query"
		}
		t.ref = "#/$defs/" + t.name
		d.w.types[u] = t
		t.schema = t.message(m, in, nil, nil)
		t.open = false
	}
	if t.schema == nil && !t.open {
		return nil
	}
	t.uses++
	p := place{schema: map[string]any{}, of: t}
	d.places = append(d.places, p)
	return p.schema
}
