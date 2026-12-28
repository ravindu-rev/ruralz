// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"bytes"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// pick is one field that an introspection selects. It is worked out once for
// the many objects it is read from.
type pick struct {
	key  string
	name string
	// deprecated is the argument includeDeprecated, and typ the type that the
	// argument name of __type names, nil for none.
	deprecated bool
	typ        *typ
	under      []pick
}

// picks returns what l selects. The types of introspection have no interface
// and no union, so l has no fragment.
func (b *builder) picks(l *level, w *output) []pick {
	if !b.c.mem.take(jsonval.ListSize[pick](len(l.nodes))) {
		return nil
	}
	out := make([]pick, len(l.nodes))
	for i, n := range l.nodes {
		b.pick(&out[i], n, w)
	}
	return out
}

// pick has p say what the field n selects. It ends w with the refusal of an
// argument that is null.
func (b *builder) pick(p *pick, n *node, w *output) {
	f := n.field.field
	p.key, p.name, p.under = f.ResponseKey(), f.Name, b.picks(&n.under, w)
	for i := range f.Arguments {
		a := &f.Arguments[i]
		if a.Name != "name" {
			p.deprecated = a.Value.Text == "true"
		} else {
			p.typ = b.c.schema.types[a.Value.Text]
		}
		if a.Value.Kind != syntax.VariableValue {
			continue
		}
		text, ok := b.c.values.get(a.Value.Text)
		switch {
		case !ok:
			// The argument has its default, or none at all.
			p.deprecated, p.typ = false, nil
		case string(text) == "null":
			w.fail(b.c.refuse(a.Value.Offset, messageVariableNull))
		case a.Name != "name":
			p.deprecated = string(text) == "true"
		default:
			// The text has escapes for what no name has.
			p.typ = b.c.schema.types[string(bytes.Trim(text, `"`))]
		}
	}
}

// introspect sets the values of the fields that read the schema, which are in
// the order of b.introspected. Its error is a *graphql.Error or the budget's.
func (b *builder) introspect(fields []Introspected) error {
	x := &introspector{schema: b.c.schema, output: newOutput(b.c.budget)}
	if len(fields) == 0 || !b.c.mem.take(jsonval.ListSize[int](len(fields))) {
		return b.c.mem.failure()
	}
	ends := make([]int, len(fields))
	for i, n := range b.introspected {
		var p pick
		b.pick(&p, n, &x.output)
		x.fail(b.c.mem.failure())
		switch {
		case p.name == "__schema":
			x.root(p.under)
		case p.typ == nil:
			x.text("null")
		default:
			x.typ(&syntax.Type{Name: p.typ.def.Name}, p.under)
		}
		ends[i] = len(x.written())
	}
	start := 0
	for i, end := range ends {
		fields[i].Value = x.written()[start:end:end]
		start = end
	}
	return x.err()
}

// introspector writes what introspection reads of a schema.
type introspector struct {
	schema *schema
	output
}

// object writes an object of the introspection type called of, with the
// value of each field from value.
func (x *introspector) object(of string, ps []pick, value func(p *pick)) {
	x.text("{")
	for i := range ps {
		if x.err() != nil {
			return
		}
		p := &ps[i]
		x.member(i, p.key)
		if p.name == typename {
			x.str(of)
			continue
		}
		value(p)
	}
	x.text("}")
}

// list writes the list of the n values that value writes.
func (x *introspector) list(n int, value func(i int)) {
	x.text("[")
	for i := 0; i < n && x.err() == nil; i++ {
		if i > 0 {
			x.text(",")
		}
		value(i)
	}
	x.text("]")
}

// optional writes s, or null for none.
func (x *introspector) optional(s string) {
	if s == "" {
		x.text("null")
		return
	}
	x.str(s)
}

// root writes the __Schema.
func (x *introspector) root(ps []pick) {
	s := x.schema
	named := func(name string, p *pick) {
		if name == "" {
			x.text("null")
			return
		}
		x.typ(&syntax.Type{Name: name}, p.under)
	}
	x.object("__Schema", ps, func(p *pick) {
		switch p.name {
		case "description":
			x.optional(s.root.Description)
		case "types":
			x.list(len(s.order), func(i int) { named(s.order[i], p) })
		case "queryType":
			named(s.roots[syntax.Query], p)
		case "mutationType":
			named(s.roots[syntax.Mutation], p)
		case "subscriptionType":
			named(s.roots[syntax.Subscription], p)
		default:
			x.list(len(s.directives), func(i int) { x.directive(s.directives[i], p.under) })
		}
	})
}

// kinds of a __Type.
func kindOf(k syntax.DefinitionKind) string {
	switch k {
	case syntax.ObjectDefinition:
		return "OBJECT"
	case syntax.InterfaceDefinition:
		return "INTERFACE"
	case syntax.UnionDefinition:
		return "UNION"
	case syntax.EnumDefinition:
		return "ENUM"
	case syntax.InputDefinition:
		return "INPUT_OBJECT"
	default:
		return "SCALAR"
	}
}

// typ writes the __Type of t.
func (x *introspector) typ(t *syntax.Type, ps []pick) {
	if t.NonNull || t.Elem != nil {
		x.object("__Type", ps, func(p *pick) {
			switch {
			case p.name == "kind" && t.NonNull:
				x.str("NON_NULL")
			case p.name == "kind":
				x.str("LIST")
			case p.name == "ofType" && t.NonNull:
				x.typ(&syntax.Type{Name: t.Name, Elem: t.Elem}, p.under)
			case p.name == "ofType":
				x.typ(t.Elem, p.under)
			default:
				x.text("null")
			}
		})
		return
	}
	of := x.schema.types[t.Name]
	d := of.def
	fields := d.Kind == syntax.ObjectDefinition || d.Kind == syntax.InterfaceDefinition
	x.object("__Type", ps, func(p *pick) {
		names := func(n int, name func(i int) string) {
			x.list(n, func(i int) { x.typ(&syntax.Type{Name: name(i)}, p.under) })
		}
		switch {
		case p.name == "kind":
			x.str(kindOf(d.Kind))
		case p.name == "name":
			x.str(d.Name)
		case p.name == "description":
			x.optional(d.Description)
		case p.name == "specifiedByURL" && syntax.FindDirective(d.Directives, "specifiedBy") != nil:
			x.optional(text(syntax.FindDirective(d.Directives, "specifiedBy"), "url"))
		case p.name == "isOneOf" && d.Kind == syntax.InputDefinition:
			x.boolean(of.oneOf)
		case p.name == "fields" && fields:
			fs := kept(d.Fields, p.deprecated)
			x.list(len(fs), func(i int) { x.field(fs[i], p.under) })
		case p.name == "interfaces" && fields:
			names(len(d.Interfaces), func(i int) string { return d.Interfaces[i].Name })
		case p.name == "possibleTypes" && (d.Kind == syntax.InterfaceDefinition || d.Kind == syntax.UnionDefinition):
			names(len(of.objects), func(i int) string { return of.objects[i] })
		case p.name == "enumValues" && d.Kind == syntax.EnumDefinition:
			x.enumValues(d.Values, p)
		case p.name == "inputFields" && d.Kind == syntax.InputDefinition:
			x.inputs(d.Fields, p)
		default:
			x.text("null")
		}
	})
}

// boolean writes b.
func (x *introspector) boolean(b bool) { x.text(strconv.FormatBool(b)) }

// kept returns the fields or arguments of fs, without the deprecated ones
// unless all is set.
func kept(fs []syntax.FieldDefinition, all bool) []*syntax.FieldDefinition {
	var out []*syntax.FieldDefinition
	for i := range fs {
		if all || syntax.FindDirective(fs[i].Directives, "deprecated") == nil {
			out = append(out, &fs[i])
		}
	}
	return out
}

// deprecation writes isDeprecated, or deprecationReason if reason is set, of
// what has the directives ds.
func (x *introspector) deprecation(ds []syntax.Directive, reason bool) {
	d := syntax.FindDirective(ds, "deprecated")
	switch {
	case !reason:
		x.boolean(d != nil)
	case d == nil:
		x.text("null")
	case d.Argument("reason") == nil:
		x.str("No longer supported")
	default:
		x.str(text(d, "reason"))
	}
}

// field writes the __Field of f.
func (x *introspector) field(f *syntax.FieldDefinition, ps []pick) {
	x.object("__Field", ps, func(p *pick) {
		switch p.name {
		case "name":
			x.str(f.Name)
		case "description":
			x.optional(f.Description)
		case "args":
			x.inputs(f.Arguments, p)
		case "type":
			x.typ(f.Type, p.under)
		default:
			x.deprecation(f.Directives, p.name == "deprecationReason")
		}
	})
}

// inputs writes the list of the __InputValue of each of fs that p asks for.
func (x *introspector) inputs(fs []syntax.FieldDefinition, p *pick) {
	in := kept(fs, p.deprecated)
	x.list(len(in), func(i int) {
		f := in[i]
		x.object("__InputValue", p.under, func(p *pick) {
			switch p.name {
			case "name":
				x.str(f.Name)
			case "description":
				x.optional(f.Description)
			case "type":
				x.typ(f.Type, p.under)
			case "defaultValue":
				if f.Default == nil {
					x.text("null")
					return
				}
				x.str(string(syntax.AppendValue(nil, f.Default)))
			default:
				x.deprecation(f.Directives, p.name == "deprecationReason")
			}
		})
	})
}

// enumValues writes the list of the __EnumValue of each of vs that p asks
// for.
func (x *introspector) enumValues(vs []syntax.EnumValueDefinition, p *pick) {
	var in []*syntax.EnumValueDefinition
	for i := range vs {
		if p.deprecated || syntax.FindDirective(vs[i].Directives, "deprecated") == nil {
			in = append(in, &vs[i])
		}
	}
	x.list(len(in), func(i int) {
		v := in[i]
		x.object("__EnumValue", p.under, func(p *pick) {
			switch p.name {
			case "name":
				x.str(v.Name)
			case "description":
				x.optional(v.Description)
			default:
				x.deprecation(v.Directives, p.name == "deprecationReason")
			}
		})
	})
}

// directive writes the __Directive of d.
func (x *introspector) directive(d *syntax.Definition, ps []pick) {
	x.object("__Directive", ps, func(p *pick) {
		switch p.name {
		case "name":
			x.str(d.Name)
		case "description":
			x.optional(d.Description)
		case "isRepeatable":
			x.boolean(d.Repeatable)
		case "locations":
			x.list(len(d.Locations), func(i int) { x.str(d.Locations[i]) })
		default:
			x.inputs(d.Arguments, p)
		}
	})
}
