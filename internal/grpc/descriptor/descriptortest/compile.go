// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptortest

import (
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// compiler reads one .proto file. It panics with a syntaxError, which compile
// turns into an error.
type compiler struct {
	name   string
	tokens []token
	at     int
	proto3 bool
}

// token is a word, number, string or punctuation mark of a source.
type token struct {
	text string
	line int
	// quoted is set for a string, whose text is its value.
	quoted bool
}

// syntaxError is what is wrong with a source.
type syntaxError struct{ msg string }

// Error returns the message.
func (e *syntaxError) Error() string { return e.msg }

// compile returns the descriptor of s, its type names as written.
func compile(s Source) (f *descriptorpb.FileDescriptorProto, err error) {
	defer func() {
		switch v := recover().(type) {
		case nil:
		case *syntaxError:
			err = v
		default:
			panic(v)
		}
	}()
	c := &compiler{name: s.Name}
	c.tokens = c.scan(s.Text)
	return c.file(), nil
}

func (c *compiler) fail(line int, format string, args ...any) {
	panic(&syntaxError{msg: fmt.Sprintf("%s:%d: %s", c.name, line, fmt.Sprintf(format, args...))})
}

// scan splits a source into tokens.
func (c *compiler) scan(s string) []token {
	var out []token
	line := 1
	word := func(b byte) bool {
		return b == '_' || b == '.' || b == '-' || b == '+' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
	}
	for i := 0; i < len(s); {
		switch b := s[i]; {
		case b == '\n':
			line++
			i++
		case b == ' ' || b == '\t' || b == '\r':
			i++
		case strings.HasPrefix(s[i:], "//"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case b == '"' || b == '\'':
			j := i + 1
			for j < len(s) && s[j] != b {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				c.fail(line, "string does not end")
			}
			v, err := strconv.Unquote(`"` + strings.ReplaceAll(s[i+1:j], `"`, `\"`) + `"`)
			if err != nil {
				c.fail(line, "string %s: %v", s[i:j+1], err)
			}
			out = append(out, token{text: v, line: line, quoted: true})
			i = j + 1
		case word(b):
			j := i
			for j < len(s) && word(s[j]) {
				j++
			}
			out = append(out, token{text: s[i:j], line: line})
			i = j
		default:
			out = append(out, token{text: string(b), line: line})
			i++
		}
	}
	return out
}

// peek returns the next token, or an empty one at the end.
func (c *compiler) peek() token {
	if c.at < len(c.tokens) {
		return c.tokens[c.at]
	}
	return token{}
}

// next returns the next token and passes it.
func (c *compiler) next() token {
	t := c.peek()
	if c.at == len(c.tokens) {
		c.fail(0, "the source ends early")
	}
	c.at++
	return t
}

// take passes the next token when it is text.
func (c *compiler) take(text string) bool {
	if t := c.peek(); t.text == text && !t.quoted && c.at < len(c.tokens) {
		c.at++
		return true
	}
	return false
}

// want passes text or fails.
func (c *compiler) want(text string) {
	if t := c.next(); t.text != text || t.quoted {
		c.fail(t.line, "found %q, want %q", t.text, text)
	}
}

// number reads an integer.
func (c *compiler) number() int32 {
	t := c.next()
	if t.text == "max" {
		return 536870911
	}
	v, err := strconv.ParseInt(t.text, 0, 32)
	if err != nil {
		c.fail(t.line, "%v", err)
	}
	return int32(v)
}

// file reads the whole file.
func (c *compiler) file() *descriptorpb.FileDescriptorProto {
	f := &descriptorpb.FileDescriptorProto{Name: proto.String(c.name)}
	for c.at < len(c.tokens) {
		t := c.next()
		switch t.text {
		case "syntax":
			c.want("=")
			if v := c.next().text; v != "proto2" {
				f.Syntax = proto.String(v)
				c.proto3 = v == "proto3"
			}
			c.want(";")
		case "edition":
			c.want("=")
			v := c.next()
			e, ok := descriptorpb.Edition_value["EDITION_"+v.text]
			if !ok {
				c.fail(v.line, "unknown edition %q", v.text)
			}
			f.Syntax = proto.String("editions")
			f.Edition = descriptorpb.Edition(e).Enum()
			c.want(";")
		case "package":
			f.Package = proto.String(c.next().text)
			c.want(";")
		case "import":
			if c.take("public") {
				f.PublicDependency = append(f.PublicDependency, int32(len(f.GetDependency()))) //nolint:gosec // G115: a test's few imports.
			}
			f.Dependency = append(f.Dependency, c.next().text)
			c.want(";")
		case "option":
			name, value := c.option()
			f.Options = orNew(f.GetOptions())
			f.Options.Features = c.feature(f.GetOptions().GetFeatures(), t.line, name, value)
			c.want(";")
		case "message":
			f.MessageType = append(f.MessageType, c.message())
		case "enum":
			f.EnumType = append(f.EnumType, c.enum())
		case "service":
			f.Service = append(f.Service, c.service())
		case "extend":
			f.Extension = append(f.Extension, c.extend(&f.MessageType)...)
		case ";":
		default:
			c.fail(t.line, "unexpected %q", t.text)
		}
	}
	return f
}

// orNew returns v, or a new one when v is nil.
func orNew[T any](v *T) *T {
	if v == nil {
		return new(T)
	}
	return v
}

// option reads "name = value" after the word option or inside brackets.
func (c *compiler) option() (name, value string) {
	name = c.next().text
	if name == "(" {
		name = "(" + c.next().text + ")"
		c.want(")")
	}
	c.want("=")
	return name, c.next().text
}

// feature sets one of the edition features, whose name starts with
// "features.".
func (c *compiler) feature(f *descriptorpb.FeatureSet, line int, name, value string) *descriptorpb.FeatureSet {
	f = orNew(f)
	switch name {
	case "features.field_presence":
		f.FieldPresence = descriptorpb.FeatureSet_FieldPresence(descriptorpb.FeatureSet_FieldPresence_value[value]).Enum()
	case "features.enum_type":
		f.EnumType = descriptorpb.FeatureSet_EnumType(descriptorpb.FeatureSet_EnumType_value[value]).Enum()
	case "features.repeated_field_encoding":
		f.RepeatedFieldEncoding = descriptorpb.FeatureSet_RepeatedFieldEncoding(descriptorpb.FeatureSet_RepeatedFieldEncoding_value[value]).Enum()
	case "features.message_encoding":
		f.MessageEncoding = descriptorpb.FeatureSet_MessageEncoding(descriptorpb.FeatureSet_MessageEncoding_value[value]).Enum()
	case "features.utf8_validation":
		f.Utf8Validation = descriptorpb.FeatureSet_Utf8Validation(descriptorpb.FeatureSet_Utf8Validation_value[value]).Enum()
	case "features.json_format":
		f.JsonFormat = descriptorpb.FeatureSet_JsonFormat(descriptorpb.FeatureSet_JsonFormat_value[value]).Enum()
	default:
		c.fail(line, "unknown option %q", name)
	}
	return f
}

// message reads a message after its keyword.
func (c *compiler) message() *descriptorpb.DescriptorProto {
	m := &descriptorpb.DescriptorProto{Name: proto.String(c.next().text)}
	c.messageBody(m)
	return m
}

// messageBody reads what stands between the braces of a message or a group.
func (c *compiler) messageBody(m *descriptorpb.DescriptorProto) {
	c.want("{")
	var optional []*descriptorpb.FieldDescriptorProto
	for !c.take("}") {
		t := c.peek()
		switch t.text {
		case "message":
			c.next()
			m.NestedType = append(m.NestedType, c.message())
		case "enum":
			c.next()
			m.EnumType = append(m.EnumType, c.enum())
		case "extend":
			c.next()
			m.Extension = append(m.Extension, c.extend(&m.NestedType)...)
		case "extensions":
			c.next()
			r := &descriptorpb.DescriptorProto_ExtensionRange{Start: proto.Int32(c.number())}
			r.End = proto.Int32(r.GetStart() + 1)
			if c.take("to") {
				r.End = proto.Int32(c.number() + 1)
			}
			c.want(";")
			m.ExtensionRange = append(m.ExtensionRange, r)
		case "reserved":
			for !c.take(";") {
				c.next()
			}
		case "option":
			c.next()
			name, value := c.option()
			c.want(";")
			m.Options = orNew(m.GetOptions())
			if name == "message_set_wire_format" {
				m.Options.MessageSetWireFormat = proto.Bool(value == "true")
				continue
			}
			m.Options.Features = c.feature(m.GetOptions().GetFeatures(), t.line, name, value)
		case "oneof":
			c.next()
			m.OneofDecl = append(m.OneofDecl, &descriptorpb.OneofDescriptorProto{Name: proto.String(c.next().text)})
			index := int32(len(m.GetOneofDecl()) - 1) //nolint:gosec // G115: a test's few oneofs.
			c.want("{")
			for !c.take("}") {
				f := c.field(m, &m.NestedType)
				f.OneofIndex = proto.Int32(index)
			}
		case ";":
			c.next()
		default:
			if f := c.field(m, &m.NestedType); f.GetProto3Optional() {
				optional = append(optional, f)
			}
		}
	}
	// A proto3 optional field sits in a oneof of its own, after the others.
	for _, f := range optional {
		f.OneofIndex = proto.Int32(int32(len(m.GetOneofDecl()))) //nolint:gosec // G115: a test's few oneofs.
		m.OneofDecl = append(m.OneofDecl, &descriptorpb.OneofDescriptorProto{Name: proto.String("_" + f.GetName())})
	}
}

// field reads a field into m. The entry of a map and the message of a group
// go to nested.
func (c *compiler) field(m *descriptorpb.DescriptorProto, nested *[]*descriptorpb.DescriptorProto) *descriptorpb.FieldDescriptorProto {
	f := c.fieldDecl(nested)
	m.Field = append(m.Field, f)
	return f
}

// fieldDecl reads a field.
func (c *compiler) fieldDecl(nested *[]*descriptorpb.DescriptorProto) *descriptorpb.FieldDescriptorProto {
	f := &descriptorpb.FieldDescriptorProto{Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
	switch {
	case c.take("repeated"):
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	case c.take("required"):
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_REQUIRED.Enum()
	case c.take("optional"):
		if c.proto3 {
			f.Proto3Optional = proto.Bool(true)
		}
	}
	typ := c.next()
	var entry *descriptorpb.DescriptorProto
	switch typ.text {
	case "map":
		c.want("<")
		key, value := &descriptorpb.FieldDescriptorProto{}, &descriptorpb.FieldDescriptorProto{}
		setType(key, c.next().text)
		c.want(",")
		setType(value, c.next().text)
		c.want(">")
		for i, v := range []*descriptorpb.FieldDescriptorProto{key, value} {
			v.Name = proto.String([]string{"key", "value"}[i])
			v.JsonName = v.Name
			v.Number = proto.Int32([]int32{1, 2}[i])
			v.Label = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
		}
		entry = &descriptorpb.DescriptorProto{
			Field:   []*descriptorpb.FieldDescriptorProto{key, value},
			Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
		}
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	case "group":
		f.Type = descriptorpb.FieldDescriptorProto_TYPE_GROUP.Enum()
	default:
		setType(f, typ.text)
	}
	name := c.next()
	f.Name = proto.String(name.text)
	c.want("=")
	f.Number = proto.Int32(c.number())
	if c.take("[") {
		for {
			c.fieldOption(f)
			if !c.take(",") {
				break
			}
		}
		c.want("]")
	}
	if typ.text == "group" {
		g := &descriptorpb.DescriptorProto{Name: proto.String(name.text)}
		c.messageBody(g)
		*nested = append(*nested, g)
		f.Name = proto.String(strings.ToLower(name.text))
		f.TypeName = proto.String(name.text)
	} else {
		c.want(";")
	}
	if entry != nil {
		entry.Name = proto.String(entryName(f.GetName()))
		f.TypeName = entry.Name
		f.Type = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
		*nested = append(*nested, entry)
	}
	if f.JsonName == nil {
		f.JsonName = proto.String(camel(f.GetName()))
	}
	return f
}

// fieldOption reads one option of a field.
func (c *compiler) fieldOption(f *descriptorpb.FieldDescriptorProto) {
	line := c.peek().line
	name, value := c.option()
	switch name {
	case "json_name":
		f.JsonName = proto.String(value)
	case "default":
		f.DefaultValue = proto.String(value)
	case "packed":
		f.Options = orNew(f.GetOptions())
		f.Options.Packed = proto.Bool(value == "true")
	default:
		f.Options = orNew(f.GetOptions())
		f.Options.Features = c.feature(f.GetOptions().GetFeatures(), line, name, value)
	}
}

// setType gives f a scalar type, or a type name whose kind link finds.
func setType(f *descriptorpb.FieldDescriptorProto, name string) {
	if v, ok := descriptorpb.FieldDescriptorProto_Type_value["TYPE_"+strings.ToUpper(name)]; ok && name == strings.ToLower(name) {
		f.Type = descriptorpb.FieldDescriptorProto_Type(v).Enum()
		return
	}
	f.TypeName = proto.String(name)
}

// camel returns the JSON name of a field.
func camel(s string) string {
	var b strings.Builder
	up := false
	for _, r := range s {
		if r == '_' {
			up = true
			continue
		}
		if up && 'a' <= r && r <= 'z' {
			r -= 'a' - 'A'
		}
		up = false
		b.WriteRune(r)
	}
	return b.String()
}

// entryName returns the name of the entry type of a map field.
func entryName(field string) string {
	var b strings.Builder
	up := true
	for _, r := range field {
		if r == '_' {
			up = true
			continue
		}
		if up && 'a' <= r && r <= 'z' {
			r -= 'a' - 'A'
		}
		up = false
		b.WriteRune(r)
	}
	return b.String() + "Entry"
}

// extend reads the extensions of one message.
func (c *compiler) extend(nested *[]*descriptorpb.DescriptorProto) []*descriptorpb.FieldDescriptorProto {
	name := c.next().text
	c.want("{")
	var out []*descriptorpb.FieldDescriptorProto
	for !c.take("}") {
		f := c.fieldDecl(nested)
		f.Extendee = proto.String(name)
		// A proto3 optional extension stands in no oneof.
		out = append(out, f)
	}
	return out
}

// enum reads an enum after its keyword.
func (c *compiler) enum() *descriptorpb.EnumDescriptorProto {
	e := &descriptorpb.EnumDescriptorProto{Name: proto.String(c.next().text)}
	c.want("{")
	for !c.take("}") {
		t := c.next()
		if t.text == "option" {
			name, value := c.option()
			e.Options = orNew(e.GetOptions())
			if name == "allow_alias" {
				e.Options.AllowAlias = proto.Bool(value == "true")
			} else {
				e.Options.Features = c.feature(e.GetOptions().GetFeatures(), t.line, name, value)
			}
			c.want(";")
			continue
		}
		c.want("=")
		e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String(t.text), Number: proto.Int32(c.number())})
		c.want(";")
	}
	return e
}

// service reads a service after its keyword.
func (c *compiler) service() *descriptorpb.ServiceDescriptorProto {
	s := &descriptorpb.ServiceDescriptorProto{Name: proto.String(c.next().text)}
	c.want("{")
	for !c.take("}") {
		c.want("rpc")
		m := &descriptorpb.MethodDescriptorProto{Name: proto.String(c.next().text)}
		m.InputType, m.ClientStreaming = c.side()
		c.want("returns")
		m.OutputType, m.ServerStreaming = c.side()
		if !c.take(";") {
			c.want("{")
			for !c.take("}") {
				c.want("option")
				c.methodOption(m)
			}
			c.take(";")
		}
		s.Method = append(s.Method, m)
	}
	return s
}

// side reads the parenthesized type of one side of a method.
func (c *compiler) side() (typ *string, stream *bool) {
	c.want("(")
	if c.take("stream") {
		stream = proto.Bool(true)
	}
	typ = proto.String(c.next().text)
	c.want(")")
	return typ, stream
}

// methodOption reads idempotency_level or google.api.http.
func (c *compiler) methodOption(m *descriptorpb.MethodDescriptorProto) {
	m.Options = orNew(m.GetOptions())
	t := c.next()
	if t.text == "idempotency_level" {
		c.want("=")
		v := descriptorpb.MethodOptions_IdempotencyLevel_value[c.next().text]
		m.Options.IdempotencyLevel = descriptorpb.MethodOptions_IdempotencyLevel(v).Enum()
		c.want(";")
		return
	}
	if t.text != "(" {
		c.fail(t.line, "unknown option %q", t.text)
	}
	c.want("google.api.http")
	c.want(")")
	c.want("=")
	c.want("{")
	m.GetOptions().ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 72295728, protowire.BytesType), c.rule()))
	c.take(";")
}

// rule reads a google.api.HttpRule in the text format, after its brace.
func (c *compiler) rule() []byte {
	numbers := map[string]protowire.Number{
		"selector": 1, "get": 2, "put": 3, "post": 4, "delete": 5, "patch": 6, "body": 7, "custom": 8,
		"additional_bindings": 11, "response_body": 12, "kind": 1, "path": 2,
	}
	var b []byte
	for !c.take("}") {
		t := c.next()
		n, ok := numbers[t.text]
		if !ok {
			c.fail(t.line, "unknown field %q of HttpRule", t.text)
		}
		c.take(":")
		b = protowire.AppendTag(b, n, protowire.BytesType)
		if c.take("{") {
			b = protowire.AppendBytes(b, c.rule())
		} else {
			b = protowire.AppendString(b, c.next().text)
		}
		if !c.take(",") {
			c.take(";")
		}
	}
	return b
}

// link writes every type name of set in full and gives its field the kind of
// the type, as protoc does.
func link(set *descriptorpb.FileDescriptorSet) error {
	kinds := map[string]descriptorpb.FieldDescriptorProto_Type{}
	var declare func(scope string, ms []*descriptorpb.DescriptorProto, es []*descriptorpb.EnumDescriptorProto)
	declare = func(scope string, ms []*descriptorpb.DescriptorProto, es []*descriptorpb.EnumDescriptorProto) {
		for _, e := range es {
			kinds[scope+"."+e.GetName()] = descriptorpb.FieldDescriptorProto_TYPE_ENUM
		}
		for _, m := range ms {
			full := scope + "." + m.GetName()
			kinds[full] = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
			declare(full, m.GetNestedType(), m.GetEnumType())
		}
	}
	scopeOf := func(f *descriptorpb.FileDescriptorProto) string {
		if f.GetPackage() == "" {
			return ""
		}
		return "." + f.GetPackage()
	}
	for _, f := range set.GetFile() {
		declare(scopeOf(f), f.GetMessageType(), f.GetEnumType())
	}
	l := &linker{kinds: kinds}
	for _, f := range set.GetFile() {
		scope := scopeOf(f)
		l.fields(scope, f.GetExtension())
		l.messages(scope, f.GetMessageType())
		for _, s := range f.GetService() {
			for _, m := range s.GetMethod() {
				m.InputType = proto.String(l.name(scope, m.GetInputType()))
				m.OutputType = proto.String(l.name(scope, m.GetOutputType()))
			}
		}
	}
	return l.err
}

// linker resolves type names against the kinds of all declared types.
type linker struct {
	kinds map[string]descriptorpb.FieldDescriptorProto_Type
	err   error
}

// name returns the full name, with its leading dot, that name means in scope.
func (l *linker) name(scope, name string) string {
	if strings.HasPrefix(name, ".") {
		return name
	}
	for s := scope; ; s = s[:strings.LastIndexByte(s, '.')] {
		if full := s + "." + name; l.kinds[full] != 0 {
			return full
		}
		if s == "" {
			l.err = fmt.Errorf("no type %q in %q", name, scope)
			return name
		}
	}
}

func (l *linker) fields(scope string, fs []*descriptorpb.FieldDescriptorProto) {
	for _, f := range fs {
		if f.Extendee != nil {
			f.Extendee = proto.String(l.name(scope, f.GetExtendee()))
		}
		if f.TypeName == nil {
			continue
		}
		f.TypeName = proto.String(l.name(scope, f.GetTypeName()))
		if f.Type == nil {
			f.Type = l.kinds[f.GetTypeName()].Enum()
		}
	}
}

func (l *linker) messages(scope string, ms []*descriptorpb.DescriptorProto) {
	for _, m := range ms {
		full := scope + "." + m.GetName()
		l.fields(full, m.GetField())
		l.fields(full, m.GetExtension())
		l.messages(full, m.GetNestedType())
	}
}
