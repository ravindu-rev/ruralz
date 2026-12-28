// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptortest

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
)

// Random returns a source with messages whose fields are of every type, label
// and presence at random, of any version of the language, and with a service
// whose methods have google.api.http rules at random that all hold. Its package
// is "r", its messages are M0 and so on, and its service is "r.S". The same
// state of r gives the same source.
func Random(r *rand.Rand) Source {
	g := &generator{Rand: r, syntax: []string{"proto2", "proto3", "2023"}[r.IntN(3)]}
	for i := range 1 + r.IntN(5) {
		g.messages = append(g.messages, &model{name: fmt.Sprintf("M%d", i)})
	}
	g.header()
	for i := range g.messages {
		g.message(i)
	}
	g.service()
	return Source{Name: "random.proto", Text: g.out.String()}
}

// generator writes a source at random.
type generator struct {
	*rand.Rand
	out      strings.Builder
	syntax   string
	messages []*model
}

// model is a message type, with what a rule can say about its fields.
type model struct {
	name   string
	fields []member
	// text says that the JSON form of the type has no members, and content that
	// the type is google.api.HttpBody.
	text, content bool
}

// member is a field of a model.
type member struct {
	name string
	// message is the type of a message that is no list, and scalar says that the
	// field is one value that a path can bind.
	message *model
	scalar  bool
	// oneof is the name of the oneof of the field, or "".
	oneof string
}

// wellKnown are the types of other files that fields have, with what a path can
// bind of them.
func wellKnown() []*model {
	one := func(names ...string) (out []member) {
		for _, n := range names {
			out = append(out, member{name: n, scalar: true})
		}
		return out
	}
	return []*model{
		{name: "google.protobuf.Any", fields: one("type_url", "value"), text: true},
		{name: "google.protobuf.Timestamp", fields: one("seconds", "nanos"), text: true},
		{name: "google.protobuf.Duration", fields: one("seconds", "nanos"), text: true},
		{name: "google.protobuf.FieldMask", text: true},
		{name: "google.protobuf.Struct", text: true},
		{name: "google.protobuf.Value", text: true},
		{name: "google.protobuf.ListValue", text: true},
		{name: "google.protobuf.Empty"},
		{name: "google.protobuf.StringValue", fields: one("value"), text: true},
		{name: "google.protobuf.Int64Value", fields: one("value"), text: true},
		{name: "google.protobuf.BoolValue", fields: one("value"), text: true},
		{name: "google.api.HttpBody", fields: one("content_type", "data"), content: true},
	}
}

func (g *generator) printf(format string, args ...any) { fmt.Fprintf(&g.out, format, args...) }

// pick returns one of list.
func pick[T any](g *generator, list ...T) T { return list[g.IntN(len(list))] }

// one reports true in one of n cases.
func (g *generator) one(n int) bool { return g.IntN(n) == 0 }

// header writes what stands before the messages, with two enums.
func (g *generator) header() {
	if g.syntax == "2023" {
		g.printf("edition = \"2023\";\n")
	} else {
		g.printf("syntax = %q;\n", g.syntax)
	}
	g.printf("package r;\n")
	for _, name := range []string{"api/annotations", "api/httpbody", "protobuf/any", "protobuf/duration", "protobuf/empty", "protobuf/field_mask", "protobuf/struct", "protobuf/timestamp", "protobuf/wrappers"} {
		g.printf("import \"google/%s.proto\";\n", name)
	}
	for i := range 2 {
		g.printf("enum E%d {\n", i)
		if g.syntax == "2023" && g.one(2) {
			g.printf("  option features.enum_type = CLOSED;\n")
		}
		g.printf("  E%d_ZERO = 0;\n", i)
		for n := range g.IntN(4) {
			g.printf("  e%d_%d = %d;\n", i, n, pick(g, 1, -1)*(1+n*pick(g, 1, 1000)))
		}
		g.printf("}\n")
	}
}

// message writes message i.
func (g *generator) message(i int) {
	m := g.messages[i]
	g.printf("message %s {\n", m.name)
	number, count := 0, g.IntN(9)
	next := func() int {
		if number += pick(g, 1, 1, 1, 1, 2, 7, 300, 100_000); number > 18_000 && number < 20_000 {
			number = 20_000
		}
		return number
	}
	for n := 0; n < count; n++ {
		if g.one(6) {
			oneof := fmt.Sprintf("choice%d", n)
			g.printf("  oneof %s {\n", oneof)
			for range 1 + g.IntN(3) {
				g.field(m, n, next(), oneof)
				n++
			}
			g.printf("  }\n")
			n--
			continue
		}
		g.field(m, n, next(), "")
	}
	g.printf("}\n")
}

// field writes a field of m, in oneof if that is not "".
func (g *generator) field(m *model, index, number int, oneof string) {
	f := member{name: fmt.Sprintf("%s%d", pick(g, "a", "b_c", "name", "user_id", "_lead", "Upper", "a_long_name_of_a_field_"), index), oneof: oneof}
	typ, label := g.typeOf(&f), ""
	var options []string
	switch {
	case oneof != "":
	case g.one(8):
		typ = fmt.Sprintf("map<%s, %s>", pick(g, "string", "string", "int32", "int64", "uint32", "uint64", "sint32", "sint64", "fixed32", "fixed64", "sfixed32", "sfixed64", "bool"), typ)
		f.message, f.scalar = nil, false
	case g.one(4):
		label = "repeated "
		if f.scalar && typ != "string" && typ != "bytes" && g.one(2) {
			if g.syntax == "2023" {
				options = append(options, "features.repeated_field_encoding = "+pick(g, "EXPANDED", "PACKED"))
			} else {
				options = append(options, "packed = "+pick(g, "true", "false"))
			}
		}
		if f.message != nil && g.syntax == "2023" && g.one(3) {
			options = append(options, "features.message_encoding = DELIMITED")
		}
		f.message, f.scalar = nil, false
	default:
		label, options = g.presence(&f, typ)
	}
	if g.one(10) {
		options = append(options, fmt.Sprintf("json_name = '%s%d'", pick(g, "two words", "é", `q"uote`, "a.b", "$&=+%"), index))
	}
	g.printf("  %s%s %s = %d", label, typ, f.name, number)
	if len(options) > 0 {
		g.printf(" [%s]", strings.Join(options, ", "))
	}
	g.printf(";\n")
	m.fields = append(m.fields, f)
}

// typeOf returns a type for f.
func (g *generator) typeOf(f *member) string {
	switch n := g.IntN(20); {
	case n < 11:
		f.scalar = true
		return pick(g, "double", "float", "int32", "int64", "uint32", "uint64", "sint32", "sint64", "fixed32", "fixed64", "sfixed32", "sfixed64", "bool", "string", "string", "string", "bytes")
	case n < 13:
		f.scalar = true
		return pick(g, "E0", "E1")
	case n < 17:
		f.message = pick(g, g.messages...)
		return f.message.name
	default:
		f.message = pick(g, wellKnown()...)
		return f.message.name
	}
}

// presence returns the label of a field that is no list and in no oneof.
func (g *generator) presence(f *member, typ string) (label string, options []string) {
	switch g.syntax {
	case "proto2":
		if f.scalar && g.one(12) {
			return "required ", nil
		}
		return "optional ", nil
	case "proto3":
		return pick(g, "", "", "optional "), nil
	}
	enum := strings.HasPrefix(typ, "E")
	switch {
	case f.scalar && g.one(12):
		options = append(options, "features.field_presence = LEGACY_REQUIRED")
	case f.scalar && !enum && g.one(2):
		options = append(options, "features.field_presence = IMPLICIT")
	case f.message != nil && g.one(3):
		options = append(options, "features.message_encoding = DELIMITED")
	}
	return "", options
}

// service writes the service.
func (g *generator) service() {
	g.printf("service S {\n")
	types := slices.Concat(g.messages, g.messages, g.messages, wellKnown())
	for i := range 1 + g.IntN(4) {
		in, out := pick(g, types...), pick(g, types...)
		g.printf("  rpc Do%d (%s) returns (%s) {\n    option (google.api.http) = {\n", i, in.name, out.name)
		g.rule(in, out, fmt.Sprintf("/v1/do%d", i))
		for n := range g.IntN(3) {
			g.printf("      additional_bindings {\n")
			g.rule(in, out, fmt.Sprintf("/v1/do%d/more%d", i, n))
			g.printf("      }\n")
		}
		g.printf("    };\n  }\n")
	}
	g.printf("}\n")
}

// bound is a field that a rule binds in its path.
type bound struct {
	path []string
	// top is the field of the request message that the path begins with, and
	// oneofs are the oneofs on the way, each after the path that leads to it.
	top    member
	oneofs []string
}

// bindable returns the fields inside m that a path can bind, but for those
// inside a type of seen.
func bindable(m *model, seen []*model) []bound {
	var out []bound
	for _, f := range m.fields {
		choice := []string{}
		if f.oneof != "" {
			choice = append(choice, f.oneof+" "+f.name)
		}
		switch {
		case f.scalar:
			out = append(out, bound{path: []string{f.name}, top: f, oneofs: choice})
		case f.message != nil && !slices.Contains(seen, f.message) && f.message != m:
			for _, b := range bindable(f.message, append(slices.Clip(seen), m)) {
				for i, o := range b.oneofs {
					b.oneofs[i] = f.name + "." + o
				}
				out = append(out, bound{path: append([]string{f.name}, b.path...), top: f, oneofs: append(slices.Clone(choice), b.oneofs...)})
			}
		}
	}
	return out
}

// rival reports whether a and b set two fields of one oneof.
func (a bound) rival(b bound) bool {
	for _, x := range a.oneofs {
		for _, y := range b.oneofs {
			i, j := strings.LastIndexByte(x, ' '), strings.LastIndexByte(y, ' ')
			if x[:i] == y[:j] && x != y {
				return true
			}
		}
	}
	return false
}

// rule writes the fields of a google.api.HttpRule whose template begins with
// path, which no other rule does.
func (g *generator) rule(in, out *model, path string) {
	verb := pick(g, "get", "get", "post", "post", "put", "patch", "delete", "HEAD", "REPORT", "*")
	var paths []bound
	all := bindable(in, nil)
	for range g.IntN(4) {
		if len(all) == 0 {
			break
		}
		b := pick(g, all...)
		if !slices.ContainsFunc(paths, func(have bound) bool { return slices.Equal(have.path, b.path) || have.rival(b) }) {
			paths = append(paths, b)
		}
	}
	body := ""
	if verb != "get" && verb != "delete" && verb != "HEAD" {
		body = g.body(in, paths)
	}
	for i, b := range paths {
		name := strings.Join(b.path, ".")
		forms := []string{"{%s}", "{%s}", "{%s=*}", "{%s=as/*}", "{%s=as/*/bs/*}"}
		if i == len(paths)-1 {
			forms = append(forms, "{%s=**}", "{%s=as/**}")
		}
		path += "/" + fmt.Sprintf(pick(g, forms...), name)
	}
	if g.one(4) {
		path += ":verb"
	}
	if strings.ToLower(verb) == verb && verb != "*" {
		g.printf("      %s: %q\n", verb, path)
	} else {
		g.printf("      custom: { kind: %q path: %q }\n", verb, path)
	}
	if body != "" {
		g.printf("      body: %q\n", body)
	}
	if len(out.fields) > 0 && g.one(3) {
		g.printf("      response_body: %q\n", pick(g, out.fields...).name)
	}
}

// body returns the body of a rule that binds paths: "", "*" or a field.
func (g *generator) body(in *model, paths []bound) string {
	// A google.api.HttpBody has no parts, and so nothing of it is in the path.
	free := func(f member) bool {
		return !slices.ContainsFunc(paths, func(b bound) bool {
			return b.top.name == f.name && (f.scalar || f.message.content) || b.top.name != f.name && f.oneof != "" && b.top.oneof == f.oneof
		})
	}
	switch {
	case g.one(3):
		return ""
	case g.one(2) || len(in.fields) == 0:
		if in.content && len(paths) > 0 {
			return ""
		}
		return "*"
	}
	if f := pick(g, in.fields...); free(f) {
		return f.name
	}
	return ""
}
