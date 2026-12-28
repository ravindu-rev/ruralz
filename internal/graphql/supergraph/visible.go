// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// checkVisible checks that what clients see can be used without what is
// @inaccessible and does not show it either, which composition sees to:
//
//   - no argument and no input field that must have a value is hidden, since
//     no client could give it one;
//   - no default value that introspection shows names a hidden enum value or
//     input field;
//   - no field is hidden that implements one which is not, since a client
//     reads its values by the interface.
//
// hidden reports whether clients see nothing of a type.
func (r *reader) checkVisible(hidden func(string) bool) {
	for _, name := range r.order {
		t := r.types[name]
		if hidden(name) {
			continue
		}
		if t.def.Kind == syntax.InputDefinition {
			for i := range t.def.Fields {
				f := &t.def.Fields[i]
				r.checkInput(f, t.hides[f.Name], hidden, quote(name+"."+f.Name), "no client could give a value of "+quote(name))
			}
			continue
		}
		for i := range t.def.Fields {
			f := &t.def.Fields[i]
			if t.hides[f.Name] || hidden(f.Type.Named()) {
				continue
			}
			for j := range f.Arguments {
				a := &f.Arguments[j]
				r.checkInput(a, r.features.hides(a.Directives), hidden, "the argument "+quote(a.Name)+" of "+quote(name+"."+f.Name), "no client could select the field")
			}
		}
		for _, i := range t.def.Interfaces {
			of := r.types[i.Name]
			if hidden(i.Name) {
				continue
			}
			for j := range of.def.Fields {
				if f := &of.def.Fields[j]; t.hides[f.Name] && !of.hides[f.Name] && !hidden(f.Type.Named()) {
					r.report(t.fields[f.Name].Offset, quote(name+"."+f.Name)+" is @inaccessible, and clients see the field "+quote(i.Name+"."+f.Name)+", which it implements", "")
				}
			}
		}
	}
	for i := range r.schema.Definitions {
		d := &r.schema.Definitions[i]
		if !forwarded(d) {
			continue
		}
		for j := range d.Arguments {
			a := &d.Arguments[j]
			r.checkInput(a, r.features.hides(a.Directives), hidden, "the argument "+quote(a.Name)+" of @"+d.Name, "no client could use the directive")
		}
	}
}

// checkInput checks the argument or input field f, which is called what and
// is @inaccessible if hides is set. without says what clients could not do
// if it is required and they do not see it.
func (r *reader) checkInput(f *syntax.FieldDefinition, hides bool, hidden func(string) bool, what, without string) {
	switch named := f.Type.Named(); {
	case required(f) && hides:
		r.report(f.Offset, what+" is required and @inaccessible, so "+without, "")
	case required(f) && hidden(named):
		r.report(f.Offset, what+" is required and has the type "+quote(named)+", which clients do not see, so "+without, "")
	case f.Default != nil && !hides && !hidden(named):
		if name := r.hiddenIn(f.Default, f.Type); name != "" {
			r.report(f.Offset, what+" has a default value with "+quote(name)+", which is @inaccessible", "")
		}
	default:
	}
}

// hiddenIn returns the first enum value or input field in the value v of the
// type t that clients do not see, or the empty string.
func (r *reader) hiddenIn(v *syntax.Value, t *syntax.Type) string {
	if v.Kind == syntax.ListValue {
		if t.Elem != nil {
			t = t.Elem
		}
		for i := range v.List {
			if name := r.hiddenIn(&v.List[i], t); name != "" {
				return name
			}
		}
		return ""
	}
	of := r.types[t.Named()]
	if of == nil {
		return ""
	}
	switch {
	case of.def.Kind == syntax.EnumDefinition && v.Kind == syntax.EnumValue:
		for i := range of.def.Values {
			if d := &of.def.Values[i]; d.Name == v.Text && r.features.hides(d.Directives) {
				return v.Text
			}
		}
	case of.def.Kind == syntax.InputDefinition:
		for i := range v.Fields {
			f := &v.Fields[i]
			if of.hides[f.Name] {
				return f.Name
			}
			if def := of.fields[f.Name]; def != nil {
				if name := r.hiddenIn(&f.Value, def.Type); name != "" {
					return name
				}
			}
		}
	default:
	}
	return ""
}
