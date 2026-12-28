// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// set is a field set: the selections that a key, @requires or @provides
// names, sorted, and their text.
type set struct {
	selections []syntax.Selection
	text       string
}

// parseSet reads a field set, which is a selection set with or without the
// braces around it, of fields and inline fragments alone. A set that names no
// field is nil. Its error is one line for a Finding.
func parseSet(src string) (*set, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, errors.New("it names no field")
	}
	if !strings.HasPrefix(src, "{") {
		src = "{" + src + "}"
	}
	d, err := syntax.ParseExecutable(src, graphql.MaxTokens)
	if err != nil {
		var e *syntax.Error
		if errors.As(err, &e) {
			return nil, errors.New(e.Msg)
		}
		return nil, err
	}
	if len(d.Operations) != 1 || len(d.Fragments) > 0 {
		return nil, errors.New("it is more than one selection set")
	}
	ss := d.Operations[0].Selections
	if err := plainSet(ss); err != nil {
		return nil, err
	}
	ss = sortSet(ss)
	return &set{ss, string(appendSet(nil, ss))}, nil
}

// plainSet returns an error for a selection set with something that a field
// set does not have: an alias, a directive, a variable, a spread.
func plainSet(ss []syntax.Selection) error {
	for i := range ss {
		s := &ss[i]
		switch {
		case s.Kind == syntax.Spread:
			return errors.New("it spreads a fragment")
		case s.Alias != "":
			return errors.New("it has an alias")
		case len(s.Directives) > 0:
			return errors.New("it has a directive")
		case s.Kind == syntax.Inline && s.Name == "":
			return errors.New("it has an inline fragment without a type")
		default:
		}
		for j := range s.Arguments {
			if holdsVariable(&s.Arguments[j].Value) {
				return errors.New("it has a variable")
			}
		}
		if err := plainSet(s.Selections); err != nil {
			return err
		}
	}
	return nil
}

// holdsVariable reports whether v is or holds a variable.
func holdsVariable(v *syntax.Value) bool {
	return v.Kind == syntax.VariableValue ||
		slices.ContainsFunc(v.List, func(e syntax.Value) bool { return holdsVariable(&e) }) ||
		slices.ContainsFunc(v.Fields, func(f syntax.Argument) bool { return holdsVariable(&f.Value) })
}

// sortSet returns ss in the order of their texts, fields before inline
// fragments, with what stands there twice put together. The planner takes
// the keys of two subgraphs for one when their texts are equal.
func sortSet(ss []syntax.Selection) []syntax.Selection {
	head := func(s syntax.Selection) string {
		s.Selections = nil
		return string(appendSet(nil, []syntax.Selection{s}))
	}
	var out []syntax.Selection
	places := map[string]int{}
	for _, s := range ss {
		h := head(s)
		if at, ok := places[h]; ok {
			out[at].Selections = append(slices.Clone(out[at].Selections), s.Selections...)
			continue
		}
		places[h] = len(out)
		out = append(out, s)
	}
	for i := range out {
		if len(out[i].Selections) > 0 {
			out[i].Selections = sortSet(out[i].Selections)
		}
	}
	slices.SortFunc(out, func(a, b syntax.Selection) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(head(a), head(b)))
	})
	return out
}

// appendSet appends the text of a field set, without braces around it.
func appendSet(dst []byte, ss []syntax.Selection) []byte {
	for i := range ss {
		s := &ss[i]
		if i > 0 {
			dst = append(dst, ' ')
		}
		if s.Kind == syntax.Inline {
			dst = append(dst, "... on "...)
		}
		dst = append(dst, s.Name...)
		for j := range s.Arguments {
			if j == 0 {
				dst = append(dst, '(')
			} else {
				dst = append(dst, ", "...)
			}
			dst = append(dst, s.Arguments[j].Name...)
			dst = append(dst, ": "...)
			dst = syntax.AppendValue(dst, &s.Arguments[j].Value)
		}
		if len(s.Arguments) > 0 {
			dst = append(dst, ')')
		}
		if len(s.Selections) > 0 {
			dst = append(dst, " { "...)
			dst = appendSet(dst, s.Selections)
			dst = append(dst, " }"...)
		}
	}
	return dst
}

// walkSet calls visit for each field of ss on the type called on, outer
// fields first, with the type each field is on. A field leads on to the type
// it has in g, which may be a narrower one than the supergraph's. The error is
// for a selection that the types do not have, and names it.
func (r *reader) walkSet(g *graph, on string, ss []syntax.Selection, visit func(on string, s *syntax.Selection)) error {
	t := r.types[on]
	for i := range ss {
		s := &ss[i]
		if s.Kind == syntax.Inline {
			if under := r.types[s.Name]; under == nil || !under.composite() {
				return errors.New("it has an inline fragment on " + quote(s.Name) + ", which is no type with fields")
			}
			if err := r.walkSet(g, s.Name, s.Selections, visit); err != nil {
				return err
			}
			continue
		}
		if s.Name == "__typename" {
			continue
		}
		f := t.fields[s.Name]
		if f == nil {
			return errors.New("it names the field " + quote(s.Name) + ", which " + quote(on) + " does not have")
		}
		next := f.Type.Named()
		if m := g.members[on]; m != nil && m.fields[s.Name] != nil {
			next = m.fields[s.Name].typ.Named()
		}
		under := r.types[next]
		if leaf := under == nil || !under.composite(); leaf == (len(s.Selections) > 0) {
			if leaf {
				return errors.New("it selects fields of " + quote(on+"."+s.Name) + ", which has none")
			}
			return errors.New("it selects no field of " + quote(on+"."+s.Name))
		}
		visit(on, s)
		if len(s.Selections) == 0 {
			continue
		}
		if err := r.walkSet(g, next, s.Selections, visit); err != nil {
			return err
		}
	}
	return nil
}
