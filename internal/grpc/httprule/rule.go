// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// BodyKind says what part of a request message the HTTP body is.
type BodyKind uint8

// The kinds of a body.
const (
	// BodyNone is a rule without body: the request has none, and every field
	// that the path does not hold is a query parameter.
	BodyNone BodyKind = iota
	// BodyAll is body "*": the body holds every field that the path does not
	// hold, and there are no query parameters.
	BodyAll
	// BodyField is a body that is the value of one field. Every other field
	// that the path does not hold is a query parameter.
	BodyField
)

// AnyMethod is the kind of a custom pattern that takes every HTTP method.
const AnyMethod = "*"

// Bodyless reports whether the requests of an HTTP method carry no body: no rule has a
// body for it, and that of a rule for every HTTP method stays unset.
func Bodyless(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodDelete, http.MethodTrace:
		return true
	default:
		return false
	}
}

// Binding is one mapping between a method and an HTTP request: the rule of a
// method, or one entry of its additional_bindings.
type Binding struct {
	method     *descriptor.Method
	template   *Template
	fields     [][]*descriptor.Field
	bodyField  *descriptor.Field
	response   *descriptor.Field
	httpMethod string
	index      int
	body       BodyKind
}

// Method returns the method that the binding calls.
func (b *Binding) Method() *descriptor.Method { return b.method }

// Index returns 0 for the rule of the method and n for entry n of its
// additional_bindings.
func (b *Binding) Index() int { return b.index }

// HTTPMethod returns the HTTP method, or [AnyMethod].
func (b *Binding) HTTPMethod() string { return b.httpMethod }

// Template returns the path template.
func (b *Binding) Template() *Template { return b.template }

// Fields returns the fields that lead from the request message to the field
// that variable i of the template binds. The last is a scalar or an enum, and
// those before it are messages. The caller does not change them.
func (b *Binding) Fields(i int) []*descriptor.Field { return b.fields[i] }

// Body says what the HTTP body holds.
func (b *Binding) Body() BodyKind { return b.body }

// BodyField returns the field of a [BodyField], or nil.
func (b *Binding) BodyField() *descriptor.Field { return b.bodyField }

// ResponseField returns the field of the response message that is the HTTP
// response body, or nil when the whole message is.
func (b *Binding) ResponseField() *descriptor.Field { return b.response }

// maxParts is how many segments and names of fields the templates of a set
// have together at the most, so that a set of a few MiB does not grow to
// hundreds of MiB when its rules are compiled.
const maxParts = 1 << 18

// Compile returns the bindings of a method, none when it has no
// google.api.http annotation: its rule, then its additional_bindings in
// order. An annotation that breaks the specification
// (https://github.com/googleapis/googleapis/blob/master/google/api/http.proto)
// gives an [*Error] under [descriptor.CodeUnusable] that names the method.
func Compile(m *descriptor.Method) ([]*Binding, error) {
	parts := 0
	return appendCompiled(nil, m, &parts)
}

// CompileAll returns the bindings of every method of set as [Compile] does, in
// the order of [descriptor.Set.Methods]. The first annotation that breaks the
// specification is the error, and so are templates with more than 262,144
// segments and names of fields together, and the end of ctx.
func CompileAll(ctx context.Context, set *descriptor.Set) ([]*Binding, error) {
	var bindings []*Binding
	parts := 0
	for m := range set.Methods() {
		err := ctx.Err()
		if err != nil {
			return nil, err
		}
		if bindings, err = appendCompiled(bindings, m, &parts); err != nil {
			return nil, err
		}
	}
	return bindings, nil
}

// appendCompiled appends the bindings of m, and adds what their templates have
// to parts.
func appendCompiled(bindings []*Binding, m *descriptor.Method, parts *int) ([]*Binding, error) {
	rule := m.HTTPRule()
	if rule == nil {
		return bindings, nil
	}
	for i := range 1 + len(rule.Additional) {
		at, one := where{method: m, additional: i}, rule
		if i > 0 {
			if one = &rule.Additional[i-1]; one.Nested {
				return nil, at.fail("has additional_bindings itself, which only the outermost rule may have")
			}
		}
		b, err := compile(at, one)
		if err != nil {
			return nil, err
		}
		*parts += len(b.template.segments)
		for _, fields := range b.fields {
			*parts += len(fields)
		}
		if *parts > maxParts {
			return nil, errcode.Wrap(descriptor.CodeUnusable, &Error{
				Msg:  fmt.Sprintf("the google.api.http rules of the descriptor set have more than %d path segments and field names", maxParts),
				Hint: "pin a descriptor set with fewer services",
			})
		}
		bindings = append(bindings, b)
	}
	return bindings, nil
}

// compile checks one rule against the types of its method.
func compile(at where, rule *descriptor.HTTPRule) (*Binding, error) {
	b := &Binding{method: at.method, httpMethod: rule.Method, index: at.additional}
	switch {
	case rule.Method == "" && rule.Path == "":
		return nil, at.fail("has no pattern, which says the HTTP method and the path")
	case rule.Method == "":
		return nil, at.failHint(`set kind to an HTTP method, or to "*" for all of them`, "has a custom pattern without a kind")
	case rule.Method != AnyMethod && !httpfield.IsToken(rule.Method):
		return nil, at.fail("has the custom kind %s, which is no HTTP method", descriptor.Quote(rule.Method))
	case rule.Method == http.MethodConnect:
		return nil, at.fail("has the custom kind CONNECT, whose requests have no path")
	}
	b.template = &Template{text: rule.Path}
	if msg := b.template.parse(); msg != "" {
		return nil, at.fail("has the path template %s, which %s", descriptor.Quote(rule.Path), msg)
	}
	if err := b.bindPath(at); err != nil {
		return nil, err
	}
	if err := b.bindBody(at, rule.Body); err != nil {
		return nil, err
	}
	if rule.ResponseBody != "" {
		if b.response = at.method.Output().ByName(rule.ResponseBody); b.response == nil {
			return nil, at.fail("has the response_body %s, which is no field of message %s",
				descriptor.Quote(rule.ResponseBody), descriptor.Quote(at.method.Output().Name()))
		}
	}
	return b, nil
}

// maxPathDepth is how many messages deep a field of a path or a query may
// lie, the depth of a JSON body.
const maxPathDepth = 64

// bindPath resolves the field of every variable of the template and checks
// that no two of them say something about one field.
func (b *Binding) bindPath(at where) error {
	variables := b.template.Variables()
	b.fields = make([][]*descriptor.Field, len(variables))
	// A place is a message or a field inside the request message, numbered
	// from the request message itself, place 0.
	type step struct {
		from  int
		field *descriptor.Field
	}
	type choice struct{ from, oneof int }
	places := make(map[step]int, len(variables))
	chosen := map[choice]*descriptor.Field{}
	for i := range variables {
		path := variables[i].Path()
		fields, err := resolvePath(at, path)
		if err != nil {
			return err
		}
		b.fields[i] = fields
		place := 0
		for n, f := range fields {
			if f.Oneof() >= 0 {
				key := choice{from: place, oneof: f.Oneof()}
				if have := chosen[key]; have != nil && have != f {
					other := append(slices.Clone(path[:n]), have.Name())
					return at.fail("binds the fields %s and %s in the path, of one oneof, which holds only one of them",
						fieldPath(other), fieldPath(path[:n+1]))
				}
				chosen[key] = f
			}
			to, met := places[step{from: place, field: f}]
			if met && n == len(fields)-1 {
				return at.fail("binds the field %s twice in the path", fieldPath(path))
			}
			if !met {
				to = len(places) + 1
				places[step{from: place, field: f}] = to
			}
			place = to
		}
	}
	return nil
}

// fieldPath quotes a field path.
func fieldPath(path []string) string { return descriptor.Quote(strings.Join(path, ".")) }

// resolvePath returns the fields that path leads through. The specification
// takes a field of a scalar or an enum type that is not repeated. A path that
// enters a message type a second time is refused too: the fields that a rule
// maps are those of the expansion of the request message, which ends where a
// type comes back.
func resolvePath(at where, path []string) ([]*descriptor.Field, error) {
	name := fieldPath(path)
	if len(path) > maxPathDepth {
		return nil, at.fail("binds the field %s in the path, more than %d messages deep", name, maxPathDepth)
	}
	m := at.method.Input()
	fields := make([]*descriptor.Field, 0, len(path))
	entered := make([]*descriptor.Message, 0, len(path))
	for i, part := range path {
		entered = append(entered, m)
		f := m.ByName(part)
		if f == nil {
			return nil, at.fail("binds the field %s in the path, and message %s has no field %s",
				name, descriptor.Quote(m.Name()), descriptor.Quote(part))
		}
		fields = append(fields, f)
		last := i == len(path)-1
		switch {
		case f.Map():
			return nil, at.fail("binds the field %s in the path, and %s is a map", name, descriptor.Quote(part))
		case f.Repeated():
			return nil, at.fail("binds the field %s in the path, and %s is repeated", name, descriptor.Quote(part))
		case last && f.IsMessage():
			return nil, at.failHint("bind a field of the message", "binds the field %s in the path, which is a message, %s, and no single value",
				name, descriptor.Quote(f.Message().Name()))
		case last:
			return fields, nil
		case !f.IsMessage():
			return nil, at.fail("binds the field %s in the path, and %s is no message", name, descriptor.Quote(part))
		}
		m = f.Message()
		for _, have := range entered {
			if have == m {
				return nil, at.fail("binds the field %s in the path, which enters message %s a second time", name, descriptor.Quote(m.Name()))
			}
		}
	}
	return fields, nil
}

// bindBody resolves the body of the rule.
func (b *Binding) bindBody(at where, body string) error {
	if body == "" {
		return nil
	}
	if Bodyless(b.httpMethod) {
		return at.failHint("leave body out, so that the fields become query parameters, or use another HTTP method",
			"has a body on %s, whose requests carry none", b.httpMethod)
	}
	in := at.method.Input()
	if body == "*" {
		b.body = BodyAll
		if in.WellKnown() == descriptor.HTTPBody && len(b.fields) > 0 {
			return at.partOfBody(b.template.Variables()[0].Path())
		}
		return nil
	}
	f := in.ByName(body)
	switch {
	case f == nil && strings.Contains(body, "."):
		return at.failHint("name a field of the request message itself",
			"has the body %s, which is no top-level field of message %s", descriptor.Quote(body), descriptor.Quote(in.Name()))
	case f == nil:
		return at.fail("has the body %s, which is no field of message %s", descriptor.Quote(body), descriptor.Quote(in.Name()))
	}
	for i, fields := range b.fields {
		switch {
		case fields[0] == f && len(fields) == 1:
			return at.fail("binds the field %s both in the path and as the body", descriptor.Quote(body))
		case fields[0] == f && f.Message().WellKnown() == descriptor.HTTPBody:
			return at.partOfBody(b.template.Variables()[i].Path())
		case fields[0] != f && f.Oneof() >= 0 && fields[0].Oneof() == f.Oneof():
			return at.fail("binds the field %s in the path and %s as the body, of one oneof, which holds only one of them",
				descriptor.Quote(fields[0].Name()), descriptor.Quote(body))
		}
	}
	b.body, b.bodyField = BodyField, f
	return nil
}

// partOfBody returns the error of a path that binds a field of a
// google.api.HttpBody which is the body as well: the content of the body is the
// message as a whole.
func (w where) partOfBody(path []string) error {
	return w.fail("binds the field %s in the path, and its body is a google.api.HttpBody, which has no parts", fieldPath(path))
}
