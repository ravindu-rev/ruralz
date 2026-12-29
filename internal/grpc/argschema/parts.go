// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package argschema

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
)

// maxNames is how many names a parameter of a query has at the most, as many as
// [message.Builder.Add] follows.
const maxNames = 64

// Parts are what the requests of a rule hold, each part on its own, as an OpenAPI document
// describes an operation. The schemas are decoded JSON documents that belong to the caller.
type Parts struct {
	// Path has the schema of each wildcard of the path, from left to right.
	Path []map[string]any
	// Query are the parameters of the query, by name.
	Query []Parameter
	// Body is the schema of a JSON body, or nil where nothing in one is left to set.
	Body map[string]any
	// Needed is set when no request goes without the body.
	Needed bool
	// Content is set for a body that is a google.api.HttpBody, which takes any content.
	Content bool
	// Choices says which parameters exclude one another, or is "".
	Choices string
	// Bytes is about how many bytes the schemas and the names have.
	Bytes int
}

// Parameter is a parameter of the query.
type Parameter struct {
	// Name are the names of the fields that lead to the value, with a point between them.
	Name string
	// Needed is set when no request goes without the parameter.
	Needed bool
	// Schema is that of the value, or of the list whose elements are a parameter each.
	Schema map[string]any
}

// named is a type that has a name in a descriptor set: a [descriptor.Message] or a
// [descriptor.Enum].
type named interface{ Name() string }

// Types holds the message types and the enums that the [Parts] of the rules of one
// descriptor set refer to, each once however many refer to it.
type Types struct {
	ref     string
	schemas map[string]map[string]any
}

// NewTypes returns Types that a schema refers to by ref and the full name of the type:
// "#/components/schemas/shop.v1.Cart" for the ref "#/components/schemas/".
func NewTypes(ref string) *Types {
	return &Types{ref: ref, schemas: map[string]map[string]any{}}
}

// Schemas returns the schema of each type that the Parts so far refer to, and of those
// that these refer to, by its full name. It depends on the type alone. The caller does not
// change the map while it still calls [Types.Parts].
func (t *Types) Schemas() map[string]map[string]any { return t.schemas }

// Parts returns what the requests of the rule b hold that have an HTTP method and a path
// with the segments path, one that the template of b matches. The fields are those of [Of],
// and stand where the request has them:
//
//   - A field in a message of the query has the names of both with a point between them. A
//     message type inside itself has no parameters there, which would have no end.
//   - A body is that of the rule: the field that it names, or the message without what the
//     path sets, in the JSON form of its type.
//
// The error is an [*Error] for a field that the path binds very deep inside the message,
// and for schemas that have more than about [MaxBytes]. The types that they refer to do
// not count.
func (t *Types) Parts(b *httprule.Binding, method string, path []httprule.Segment) (*Parts, error) {
	d := &definition{w: &writer{left: MaxBytes, body: inBody, ref: t.ref}}
	if httprule.Bodyless(method) {
		d.w.body = unset
	}
	set, err := boundBy(b)
	if err != nil {
		return nil, err
	}
	p := &Parts{}
	for i, s := range path {
		if s.Kind != httprule.Literal {
			p.Path = append(p.Path, d.segment(b, i))
		}
	}
	m, field := b.Method().Input(), b.BodyField()
	if b.Body() != httprule.BodyAll {
		var say []string
		d.query(p, &say, &inside{message: m, set: set, body: field, needed: true})
		slices.SortFunc(p.Query, func(x, y Parameter) int { return cmp.Compare(x.Name, y.Name) })
		p.Choices = strings.Join(say, " ")
	}
	switch {
	case d.w.body == unset, b.Body() == httprule.BodyNone:
	case b.Body() == httprule.BodyAll:
		d.wholeBody(p, m, set)
	default:
		d.fieldBody(p, field, set)
	}
	if d.w.left < 0 {
		return nil, &Error{Msg: fmt.Sprintf("the parameters and the body of its requests have more than %d bytes", MaxBytes)}
	}
	p.Bytes = MaxBytes - d.w.left
	t.add(d.w.refers)
	return p, nil
}

// wholeBody writes the body of a rule that has all of the message m in it, but for the
// fields in set.
func (d *definition) wholeBody(p *Parts, m *descriptor.Message, set bound) {
	switch {
	case isContent(m):
		p.Content = true
	case !byFields(m):
		p.Body = d.typed(m, inBody)
	case len(set) > 0:
		p.restOf(d.message(m, inBody, set, nil))
	case hasMembers(m):
		p.Body, p.Needed = d.typed(m, inBody), m.Required() > 0
	}
}

// hasMembers reports whether a JSON object for m has a member.
func hasMembers(m *descriptor.Message) bool {
	for f := range m.Fields() {
		if nameOf(m, f, inBody) != "" {
			return true
		}
	}
	return false
}

// fieldBody writes the body of a rule that has the field f in it, but for the fields of f
// in set.
func (d *definition) fieldBody(p *Parts, f *descriptor.Field, set bound) {
	inner, inPath := set[f]
	switch {
	case !f.Repeated() && isContent(f.Message()):
		p.Content = true
	case !inPath:
		p.Body, p.Needed = d.field(f, inBody), f.Required()
	case byFields(f.Message()):
		p.restOf(d.message(f.Message(), inBody, inner, nil))
	}
}

// restOf sets the body to the schema s of what the path leaves of a message.
func (p *Parts) restOf(s map[string]any) {
	if s["properties"] != nil {
		p.Body, p.Needed = s, s["required"] != nil
	}
}

// inside is a message whose fields are parameters of a query.
type inside struct {
	message *descriptor.Message
	// prefix stands before the names of the fields.
	prefix string
	// set are the fields that the path sets, and body is the one that is the body.
	set  bound
	body *descriptor.Field
	// needed is set when no request goes without the message.
	needed bool
	// around is the message that has it in a field, nil for the request message, and depth
	// how many are around it.
	around *inside
	depth  int
}

// ends reports whether the parameters end in front of at: its type is around it already, or
// they would have too many names.
func (at *inside) ends() bool {
	for a := at.around; a != nil; a = a.around {
		if a.message == at.message {
			return true
		}
	}
	return at.depth >= maxNames
}

// query adds the parameters for the fields of a message, and to say which of them exclude
// one another.
func (d *definition) query(p *Parts, say *[]string, at *inside) {
	if at.ends() {
		return
	}
	taken, oneofs := map[int]bool{}, map[int][]string{}
	for f := range at.set {
		taken[f.Oneof()] = f.Oneof() >= 0
	}
	place := len(*say)
	for f := range at.message.Fields() {
		if d.w.left--; d.w.left < 0 {
			return
		}
		inner, inPath := at.set[f]
		own, before := nameOf(at.message, f, inQuery), len(p.Query)
		name := at.prefix + own
		switch {
		case f == at.body:
			name = "the body"
		case own == "", inPath && inner == nil, !inPath && taken[f.Oneof()]:
			continue
		case inPath, setByFields(f):
			d.query(p, say, &inside{
				message: f.Message(), prefix: name + ".", set: inner,
				needed: at.needed && (inPath || f.Required()), around: at, depth: at.depth + 1,
			})
		default:
			if s := d.field(f, inQuery); s != nil {
				d.w.member(name)
				p.Query = append(p.Query, Parameter{Name: name, Needed: at.needed && f.Required(), Schema: s})
			}
		}
		if f.Oneof() >= 0 && (f == at.body || len(p.Query) > before) {
			oneofs[f.Oneof()] = append(oneofs[f.Oneof()], name)
		}
	}
	if s := choices(oneofs); s != "" {
		d.w.left -= len(s)
		*say = slices.Insert(*say, place, s)
	}
}

// setByFields reports whether a query sets the message in f by the fields of the message,
// and not by one text.
func setByFields(f *descriptor.Field) bool {
	if f.Repeated() || f.Kind() != protoreflect.MessageKind && f.Kind() != protoreflect.GroupKind {
		return false
	}
	switch f.Message().WellKnown() {
	case descriptor.Timestamp, descriptor.Duration, descriptor.FieldMask, descriptor.Wrapper:
		return false
	default:
		return true
	}
}

// reference returns the schema of a value of a type that stands in [Types].
func (w *writer) reference(t named) map[string]any {
	w.refers = append(w.refers, t)
	ref := w.ref + t.Name()
	w.left -= len(ref)
	return map[string]any{"$ref": ref}
}

// add writes the types in open that are not there yet, and those that they refer to.
func (t *Types) add(open []named) {
	for len(open) > 0 {
		next := open[len(open)-1]
		open = open[:len(open)-1]
		if _, ok := t.schemas[next.Name()]; ok {
			continue
		}
		// A set has each type once, so what they have together has a bound of its own.
		d := &definition{w: &writer{left: math.MaxInt, body: inBody, ref: t.ref}}
		switch v := next.(type) {
		case *descriptor.Enum:
			t.schemas[v.Name()] = d.w.names(v)
		case *descriptor.Message:
			t.schemas[v.Name()] = d.message(v, inBody, nil, nil)
		}
		open = append(open, d.w.refers...)
	}
}
