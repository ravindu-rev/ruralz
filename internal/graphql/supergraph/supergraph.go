// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"cmp"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// Code is the code of a Finding about a supergraph or a subgraph of it
// (docs/architecture/02-configuration-model.md "Error codes").
const Code = "RZ-CFG-062"

// Supergraph is what a supergraph SDL says. It never changes.
type Supergraph struct {
	// Subgraphs are the subgraphs, in the order the SDL lists them.
	Subgraphs []Subgraph
	// Definition is the schema that operations are planned against, as SDL:
	// every type and field of the supergraph, with @inaccessible on the
	// object types and enum values that no answer may show. Each union is an
	// interface without fields in it, as in the SDL of the subgraphs.
	Definition string
	// Fields are the fields of object types and interfaces that take
	// arguments, in the order of their types.
	Fields []ArgumentField

	schema *schema
	// added are the names of the fields that a plan may select beside those
	// of the operation.
	added map[string]bool
}

// API returns the schema that clients see and introspect, as SDL: every type,
// field, argument and enum value but those that are @inaccessible.
func (s *Supergraph) API() string { return s.schema.sdl() }

var _ graphql.Types = (*Supergraph)(nil)

// RootType returns the name of the type whose fields a client's operation of the
// type t selects, and "" where clients have no such operation.
func (s *Supergraph) RootType(t syntax.OperationType) string { return s.schema.roots[t] }

// FieldType returns the type of the field called name on the type called on, as
// clients see them, and nil where on has no such field. Nobody changes it.
func (s *Supergraph) FieldType(on, name string) *syntax.Type {
	if t := s.schema.types[on]; t == nil || !t.composite() {
		return nil
	}
	if f := s.schema.field(on, name); f != nil {
		return f.Type
	}
	return nil
}

// PlainType reports whether no value of the type called name has anything in it: a
// scalar of GraphQL itself, or an enum. Any other scalar may hold any JSON value.
func (s *Supergraph) PlainType(name string) bool {
	t := s.schema.types[name]
	return t != nil && (t.def.Kind == syntax.EnumDefinition || builtin(name))
}

// Subgraph is one subgraph, as the planner needs it. Its lists hold no
// pointer to the SDL.
type Subgraph struct {
	// Name is the name that graphql.subgraphs maps to an Upstream.
	Name string
	// Path is the path the subgraph is called at, from its URL in the
	// supergraph.
	Path string
	// Position is where the SDL lists the subgraph.
	Position syntax.Position
	// SDL is the schema the subgraph serves, as far as the supergraph shows
	// it, without any directive of federation. It is empty for a subgraph
	// that has no type.
	SDL string
	// Entities are the object types that the subgraph's _entities field
	// resolves.
	Entities []string
	// Roots are the types a request to the subgraph can begin at, the root
	// operation types and those with a key, and Children the others.
	Roots    []Node
	Children []Node
	Keys     []FieldSet
	Requires []FieldSet
	Provides []FieldSet
	// EntityInterfaces are the interfaces with a key, and InterfaceObjects
	// the object types that stand for an interface of another subgraph.
	EntityInterfaces []Abstract
	InterfaceObjects []Abstract
}

// Node is an object type, an interface or a union of a subgraph with its
// fields: those the subgraph resolves, and those it only knows, whose values
// it has where a key or @provides says so.
type Node struct {
	Type     string
	Fields   []string
	External []string
}

// FieldSet is the selection a key, a @requires or a @provides names, in one
// form: two field sets that name the same fields are equal.
type FieldSet struct {
	Type string
	// Field is the field with the @requires or @provides, empty for a key.
	Field string
	Set   string
	// SourceOnly is set for a key that the subgraph returns and resolves no
	// entity by.
	SourceOnly bool
	// Conditional is set for a key with a field that the subgraph returns
	// only below a field that provides it.
	Conditional bool
}

// Abstract is an interface with the object types that implement it.
type Abstract struct {
	Interface string
	Objects   []string
}

// ArgumentField is a field that takes arguments.
type ArgumentField struct {
	Type      string
	Field     string
	Arguments []string
}

// Read reads a supergraph SDL. It returns nil and what is wrong, in the order
// of the document and graphql.MaxFindings of it at most, for one that Ruralz
// cannot serve as it is written.
func Read(sdl string) (*Supergraph, []graphql.Finding) {
	r := &reader{source: sdl}
	schema, err := syntax.ParseSchema(sdl)
	if err != nil {
		var e *syntax.Error
		if errors.As(err, &e) {
			r.report(e.Offset, "the supergraph does not parse: "+e.Msg, "")
		} else {
			r.report(0, "the supergraph does not parse", "")
		}
		return nil, r.found()
	}
	r.schema = schema
	// Each step reads what the one before it found sound.
	for _, step := range []func(){r.readFeatures, r.readTypes, r.checkTypes, r.readGraphs, r.readMembers, r.checkMembers} {
		if step(); len(r.findings) > 0 {
			return nil, r.found()
		}
	}
	s := &Supergraph{Definition: r.definition(), Fields: r.argumentFields(), schema: r.clientSchema(), added: r.addedFields()}
	for _, g := range r.graphs {
		s.Subgraphs = append(s.Subgraphs, r.subgraph(g))
	}
	if len(r.findings) > 0 {
		return nil, r.found()
	}
	r.weigh(s)
	return s, nil
}

// Check compares the subgraphs that a Route maps to Upstreams, by the names
// of its graphql.subgraphs entries, with those of the supergraph. It returns
// a Finding for each subgraph without an entry, at the place the SDL lists
// it, and for each entry that names no subgraph, graphql.MaxFindings of them at
// most. A subgraph has one entry at most, which the schema of the Route's list
// sees to.
func (s *Supergraph) Check(mapped []string) []graphql.Finding {
	var fs []graphql.Finding
	entries, names := map[string]bool{}, map[string]bool{}
	for _, name := range mapped {
		entries[name] = true
	}
	for i := range s.Subgraphs {
		g := &s.Subgraphs[i]
		names[g.Name] = true
		if !entries[g.Name] && len(fs) < graphql.MaxFindings {
			fs = append(fs, graphql.Finding{
				Code: Code, Subgraph: g.Name, Position: g.Position,
				Message: "the subgraph " + quote(g.Name) + " of the supergraph has no entry in graphql.subgraphs",
				Hint:    "map it to the graphql Upstream that serves it",
			})
		}
	}
	for _, name := range mapped {
		if !names[name] && len(fs) < graphql.MaxFindings {
			fs = append(fs, graphql.Finding{
				Code: Code, Subgraph: name,
				Message: "the supergraph has no subgraph " + quote(name),
				Hint:    "it has " + s.names(),
			})
		}
	}
	return fs
}

// names lists the names of the subgraphs, the first few of many.
func (s *Supergraph) names() string {
	const most = 10
	var names []string
	for i := range s.Subgraphs {
		if i == most {
			return strings.Join(names, ", ") + " and " + strconv.Itoa(len(s.Subgraphs)-most) + " more"
		}
		names = append(names, quote(s.Subgraphs[i].Name))
	}
	return strings.Join(names, ", ")
}

// reader reads one supergraph.
type reader struct {
	source string
	schema *syntax.Schema
	// findings hold their offsets until found gives them their places.
	findings []finding
	features features
	// types are the types of the graph itself, without those that belong to
	// a linked specification, and order their names as the SDL has them.
	types map[string]*typ
	order []string
	roots map[syntax.OperationType]string
	// graphs are the subgraphs in the order of the SDL.
	graphs []*graph
	// asked holds the fields that a @requires names, and whether it gives
	// them arguments.
	asked map[string]bool
}

// finding is a Finding at a byte offset.
type finding struct {
	offset  int
	message string
	hint    string
}

// report adds a finding at the byte offset off of the SDL.
func (r *reader) report(off int, message, hint string) {
	r.findings = append(r.findings, finding{off, message, hint})
}

// found returns the first findings in the order of the document.
func (r *reader) found() []graphql.Finding {
	slices.SortStableFunc(r.findings, func(a, b finding) int { return cmp.Compare(a.offset, b.offset) })
	var fs []graphql.Finding
	for i, f := range r.findings {
		if i == graphql.MaxFindings {
			break
		}
		fs = append(fs, graphql.Finding{Code: Code, Message: f.message, Hint: f.hint, Position: syntax.PositionOf(r.source, f.offset)})
	}
	return fs
}

// maxQuoted is how many characters of a text of the SDL or the Bundle a message
// quotes, so a hostile one makes no finding large
// (docs/architecture/02-configuration-model.md "Diagnostics and source map").
const maxQuoted = 64

// quote writes a text of the SDL or the Bundle in a message, the beginning
// of a long one.
func quote(s string) string {
	n := 0
	for i := range s {
		if n == maxQuoted {
			s = s[:i] + "..."
			break
		}
		n++
	}
	return strconv.Quote(s)
}

// typ is one type of the supergraph, or of the schema that clients see.
type typ struct {
	def    *syntax.Definition
	fields map[string]*syntax.FieldDefinition
	// objects are the names of the object types that a value of the type
	// can have: the implementations of an interface, the members of a
	// union, an object type itself.
	objects []string
	// hidden is set for a type that clients do not see, and hides the
	// names of such fields of one they do. The schema they see has neither.
	hidden bool
	hides  map[string]bool
	// sizes says how long the lists of its fields are, for those with a
	// @listSize.
	sizes map[string]*listSize
	// Only a type of the schema that clients see has the rest: among holds
	// the objects of a type with fields, values those of an enum, required
	// counts the fields an input object cannot be without, and oneOf is set
	// for one that has exactly one field. load is that of a type with fields,
	// but for those that the schema is read by.
	among    map[string]bool
	values   map[string]bool
	required int
	oneOf    bool
	load     *load
}

// composite reports whether values of the type have fields to select.
func (t *typ) composite() bool {
	switch t.def.Kind {
	case syntax.ObjectDefinition, syntax.InterfaceDefinition, syntax.UnionDefinition:
		return true
	default:
		return false
	}
}

// builtin reports whether name is a scalar that every schema has.
func builtin(name string) bool {
	switch name {
	case "Int", "Float", "String", "Boolean", "ID":
		return true
	default:
		return false
	}
}

// readTypes collects the types of the graph and the root operation types.
func (r *reader) readTypes() {
	r.types = map[string]*typ{}
	r.roots = map[syntax.OperationType]string{}
	var schema *syntax.Definition
	for i := range r.schema.Definitions {
		d := &r.schema.Definitions[i]
		switch {
		case d.Extend:
			r.report(d.Offset, "the supergraph extends a definition, and a composed one has definitions alone", "")
			continue
		case d.Kind == syntax.SchemaDefinition:
			if schema != nil {
				r.report(d.Offset, "the supergraph has a second schema definition", "")
			}
			schema = d
			continue
		case d.Kind == syntax.DirectiveDefinition, r.features.own(d.Name), builtin(d.Name):
			continue
		case strings.HasPrefix(d.Name, "__"):
			r.report(d.Offset, "the type "+quote(d.Name)+" has a name that GraphQL keeps for itself", "")
			continue
		case r.types[d.Name] != nil:
			r.report(d.Offset, "the type "+quote(d.Name)+" is defined twice", "")
			continue
		default:
		}
		t := &typ{def: d, hidden: r.features.hides(d.Directives)}
		if len(d.Fields) > 0 {
			t.fields = make(map[string]*syntax.FieldDefinition, len(d.Fields))
		}
		for j := range d.Fields {
			f := &d.Fields[j]
			t.fields[f.Name] = f
			if r.features.hides(f.Directives) {
				if t.hides == nil {
					t.hides = map[string]bool{}
				}
				t.hides[f.Name] = true
			}
			r.readListSize(t, f)
		}
		r.types[d.Name] = t
		r.order = append(r.order, d.Name)
	}
	r.readRoots(schema)
	findObjects(r.types, r.order)
}

// findObjects works out the objects of the types called names.
func findObjects(types map[string]*typ, names []string) {
	for _, name := range names {
		d := types[name].def
		switch d.Kind {
		case syntax.ObjectDefinition:
			types[name].objects = []string{name}
			for _, i := range d.Interfaces {
				if t := types[i.Name]; t != nil && t.def.Kind == syntax.InterfaceDefinition {
					t.objects = append(t.objects, name)
				}
			}
		case syntax.UnionDefinition:
			for _, m := range d.Members {
				types[name].objects = append(types[name].objects, m.Name)
			}
		default:
		}
	}
}

// readRoots reads the schema definition d. The planner knows the root
// operation types by their usual names alone, which composition gives them.
func (r *reader) readRoots(d *syntax.Definition) {
	for _, root := range d.Roots {
		usual := map[syntax.OperationType]string{syntax.Query: "Query", syntax.Mutation: "Mutation", syntax.Subscription: "Subscription"}[root.Operation]
		if root.Type != usual {
			r.report(root.Offset, "the "+string(root.Operation)+" type of the supergraph is called "+quote(root.Type)+", and composition calls it "+usual, "")
			continue
		}
		if t := r.types[root.Type]; t == nil || t.def.Kind != syntax.ObjectDefinition {
			r.report(root.Offset, "the supergraph defines no object type "+quote(root.Type), "")
			continue
		}
		r.roots[root.Operation] = root.Type
	}
	if len(r.findings) == 0 && r.roots[syntax.Query] == "" {
		r.report(d.Offset, "the supergraph has no query type", "")
	}
}

// isRoot reports whether name is a root operation type.
func (r *reader) isRoot(name string) bool {
	return name != "" && (name == r.roots[syntax.Query] || name == r.roots[syntax.Mutation] || name == r.roots[syntax.Subscription])
}

// missing returns what the definition d of a type has none of and GraphQL
// asks for, or "".
func missing(d *syntax.Definition) string {
	switch d.Kind {
	case syntax.ObjectDefinition, syntax.InterfaceDefinition, syntax.InputDefinition:
		if len(d.Fields) == 0 {
			return "field"
		}
	case syntax.EnumDefinition:
		if len(d.Values) == 0 {
			return "value"
		}
	case syntax.UnionDefinition:
		if len(d.Members) == 0 {
			return "member"
		}
	default:
	}
	return ""
}

// checkTypes checks that every type has something in it, and that each type a
// definition names is there and of a kind that may stand in its place.
func (r *reader) checkTypes() {
	for _, name := range r.order {
		d := r.types[name].def
		if what := missing(d); what != "" {
			r.report(d.Offset, "the type "+quote(name)+" has no "+what, "")
		}
		for j := range d.Fields {
			f := &d.Fields[j]
			r.checkReference(name, f, d.Kind == syntax.InputDefinition)
			for k := range f.Arguments {
				r.checkReference(name+"."+f.Name, &f.Arguments[k], true)
			}
		}
		for _, i := range d.Interfaces {
			t := r.types[i.Name]
			if t == nil || t.def.Kind != syntax.InterfaceDefinition {
				r.report(i.Offset, quote(name)+" implements "+quote(i.Name)+", which is no interface of the supergraph", "")
				continue
			}
			for j := range t.def.Fields {
				if f := t.def.Fields[j].Name; r.types[name].fields[f] == nil {
					r.report(i.Offset, quote(name)+" implements "+quote(i.Name)+" without its field "+quote(f), "")
				}
			}
			for _, over := range t.def.Interfaces {
				if !slices.ContainsFunc(d.Interfaces, func(n syntax.NamedType) bool { return n.Name == over.Name }) {
					r.report(i.Offset, quote(name)+" implements "+quote(i.Name)+", and not "+quote(over.Name)+", which that implements", "")
				}
			}
		}
		for _, m := range d.Members {
			if t := r.types[m.Name]; t == nil || t.def.Kind != syntax.ObjectDefinition {
				r.report(m.Offset, "the union "+quote(name)+" has the member "+quote(m.Name)+", which is no object type of the supergraph", "")
			}
		}
	}
}

// checkReference checks the type of the field or argument f of owner, which
// takes an input type if input is set, and has an output type otherwise.
func (r *reader) checkReference(owner string, f *syntax.FieldDefinition, input bool) {
	name := f.Type.Named()
	if builtin(name) {
		return
	}
	t := r.types[name]
	switch {
	case t == nil:
		r.report(f.Offset, quote(owner+"."+f.Name)+" has the type "+quote(name)+", which the supergraph does not define", "")
	case input && t.composite():
		r.report(f.Offset, quote(owner+"."+f.Name)+" takes a value of "+quote(name)+", which is no input type", "")
	case !input && t.def.Kind == syntax.InputDefinition:
		r.report(f.Offset, quote(owner+"."+f.Name)+" has the type "+quote(name)+", which is an input type", "")
	default:
	}
}
