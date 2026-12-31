// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restparam

import (
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// maxDepth is how many objects and lists stand inside one another in a schema. It says
// nothing of what is deeper, so that no schema nests deeper than a Bundle may.
const maxDepth = 16

// member is a value in the body, or the body itself, with what the reads say of it.
type member struct {
	claims []claim
	needed bool
	// members are those that a read goes to, and sought the names that an in looks for,
	// which are members of an object and elements of a list.
	members map[string]*member
	sought  []string
}

// add adds a read of the body, for a variable of the type of.
func (m *member) add(r *expr.Read, of *syntax.Type) {
	names, always := r.Names, r.Always
	if r.As == expr.AsMember {
		last := len(names) - 1
		in := m.to(names[:last], false)
		in.sought = append(in.sought, names[last])
		return
	}
	if len(names) == 0 && r.As != expr.AsContainer {
		// A body that is not there is null, which most programs take.
		always = always && r.As == expr.AsResult && of != nil && of.NonNull
	}
	at := m.to(names, always)
	if !r.TakesValue() {
		return
	}
	c := claim{always: r.Always}
	if r.As == expr.AsResult && of != nil {
		if c.schema = valuesOf(of, maxDepth-len(names)); c.schema != nil {
			c.key = of.String()
		}
	}
	at.claims = append(at.claims, c)
}

// to returns the member that names lead to from m. always is set when every run goes there,
// so that each on the way is needed.
func (m *member) to(names []string, always bool) *member {
	m.needed = m.needed || always
	for _, name := range names {
		next := m.members[name]
		if next == nil {
			if m.members == nil {
				m.members = map[string]*member{}
			}
			next = new(member)
			m.members[name] = next
		}
		next.needed = next.needed || always
		m = next
	}
	return m
}

// schema returns the JSON Schema of m, with depth objects at most inside one another. It
// takes any JSON where the reads say nothing.
func (m *member) schema(depth int) *tree.Node {
	switch s := agreed(m.claims); {
	case depth <= 0, len(m.members) == 0 && s == nil:
		return object()
	case len(m.members) == 0:
		return s
	}
	names := slices.AppendSeq(slices.Clone(m.sought), maps.Keys(m.members))
	slices.Sort(names)
	properties, required := object(), list()
	for _, name := range slices.Compact(names) {
		s := object()
		if in := m.members[name]; in != nil {
			s = in.schema(depth - 1)
			if in.needed {
				required.Items = append(required.Items, text(name))
			}
		}
		properties.Members = append(properties.Members, field(name, s))
	}
	out := object(field("properties", properties))
	if len(required.Items) > 0 {
		out.Members = append(out.Members, field("required", required))
	}
	if len(m.claims) == 0 || len(required.Items) > 0 {
		// Without them it may be something else for a branch of the expression.
		out.Members = append(out.Members, field("type", text("object")))
	}
	return out
}

// valuesOf returns the JSON Schema of the values that a variable of a type takes, for a
// built-in scalar (https://spec.graphql.org/September2025/#sec-Scalars.Built-in-Scalars)
// and a list, with depth lists at most inside one another. It is nil for a type that only
// the schema of the service defines.
func valuesOf(t *syntax.Type, depth int) *tree.Node {
	var kinds []string
	out := object()
	switch {
	case depth <= 0:
		return nil
	case t.Elem != nil:
		if items := valuesOf(t.Elem, depth-1); items != nil {
			out.Members = append(out.Members, field("items", items))
		}
		kinds = []string{"array"}
	case t.Name == "Int":
		out.Members = append(out.Members, field("maximum", number("2147483647")), field("minimum", number("-2147483648")))
		kinds = []string{"integer"}
	case t.Name == "Float":
		kinds = []string{"number"}
	case t.Name == "String":
		kinds = []string{"string"}
	case t.Name == "Boolean":
		kinds = []string{"boolean"}
	case t.Name == "ID":
		kinds = []string{"string", "integer"}
	default:
		return nil
	}
	if !t.NonNull {
		kinds = append(kinds, "null")
	}
	out.Members = append(out.Members, typed(kinds...).Members...)
	return out
}

// typed returns the JSON Schema of the values of kinds.
func typed(kinds ...string) *tree.Node {
	if len(kinds) == 1 {
		return object(field("type", text(kinds[0])))
	}
	all := list()
	for _, k := range kinds {
		all.Items = append(all.Items, text(k))
	}
	return object(field("type", all))
}

// object, field, list, text and number return the nodes of a JSON document.
func object(members ...tree.Member) *tree.Node {
	return &tree.Node{Kind: tree.KindMap, Members: members}
}

func field(name string, v *tree.Node) tree.Member { return tree.Member{Key: name, Value: v} }

func list(items ...*tree.Node) *tree.Node { return &tree.Node{Kind: tree.KindList, Items: items} }

func text(s string) *tree.Node { return &tree.Node{Kind: tree.KindString, Text: s} }

func number(digits string) *tree.Node { return &tree.Node{Kind: tree.KindInt, Text: digits} }
