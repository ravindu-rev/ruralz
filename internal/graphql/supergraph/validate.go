// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"math"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// checker checks one operation against the schema that clients see, by the
// rules of the GraphQL specification, September 2025, "Validation". The rules
// that need no schema were checked when the document was read. It checks each
// fragment once, however often it is spread.
type checker struct {
	schema *schema
	o      *graphql.Operation
	// variables are those the operation declares, by their names.
	variables map[string]*variable
	// fragments are the names of those checked before.
	fragments map[string]bool
	// budget is what may be written for the request, and values are its
	// variables, nil when there is no request yet.
	budget *graphql.Budget
	values *values
	// mem has what is of use until the operation is planned, and kept what the
	// request has until its end.
	mem, kept memory
	// fields are what the fields of the document select, as far as it was
	// worked out, with the numbers of their texts.
	fields  table[*syntax.Selection, *selected]
	numbers table[string, int]
	// scan reads the values of variables, one after the other, and scratch is for
	// one text at a time that is only looked at.
	scan    jsonval.Scanner
	scratch jsonval.Buffer
}

// variable is a variable that the operation declares.
type variable struct {
	def  *syntax.VariableDefinition
	used bool
	// given is the JSON text that the request has for it, until it is read, and nil
	// for none.
	given []byte
}

// The messages of a refused operation. They hold no text of the document.
const (
	messageNoRoot          = "the schema has no operation of this type"
	messageVariableType    = "a variable has a type that the schema does not have or that takes no values"
	messageUndeclared      = "the operation uses a variable that it does not declare"
	messageUnused          = "the operation declares a variable that it does not use"
	messagePosition        = "a variable stands where its type does not fit"
	messageFragmentType    = "a fragment is on a type that the schema does not have or that has no fields"
	messageFragmentApart   = "a fragment is on a type that no value here can have"
	messageNoField         = "the operation selects a field that its type does not have"
	messageNoSelection     = "the operation selects a field that returns objects without fields of them"
	messageLeaf            = "the operation selects fields of a field that returns no objects"
	messageArgument        = "the operation gives an argument that the schema does not have"
	messageNoArgument      = "the operation leaves out an argument that the schema requires"
	messageDirective       = "the operation has a directive that the schema does not have"
	messageDirectivePlace  = "a directive stands where the schema does not take it"
	messageDirectiveTwice  = "a directive stands twice in one place"
	messageNull            = "null stands where the schema takes a value"
	messageInt             = "a value is no Int, a whole number of 32 bits"
	messageFloat           = "a value is no Float, a finite number"
	messageString          = "a value is no String"
	messageBoolean         = "a value is no Boolean"
	messageID              = "a value is no ID, a string or a whole number"
	messageEnum            = "a value is none of its enum"
	messageObject          = "a value is no input object"
	messageInputField      = "an input object has a field that its type does not have"
	messageNoInputField    = "an input object lacks a field that its type requires"
	messageOneOf           = "an input object has other than one field with a value, and its type takes exactly one"
	messageOneRoot         = "a subscription selects other than one field of the schema's subscription type"
	messageConditionalRoot = "a subscription has @skip or @include on what it selects first"
	messageMerge           = "the operation selects two things under one name that no result can hold together"
)

// refuse returns the refusal of the operation at the byte offset off of its
// document. Where there was no memory for something, that is the error: what is
// missing then is no fault of the operation.
func (c *checker) refuse(off int, message string) error {
	if c.mem.failed() {
		return c.mem.failure()
	}
	return &graphql.Error{Code: graphql.CodeRefused, Message: message, Position: syntax.PositionOf(c.o.Document.Source, off)}
}

// newChecker returns a checker of o, which writes at most what b has.
func newChecker(s *schema, o *graphql.Operation, b *graphql.Budget) *checker {
	c := &checker{schema: s, o: o, budget: b, mem: newMemory(b)}
	c.kept = c.mem.beside()
	c.scratch.Reset(&c.mem, 0)
	return c
}

// scratched returns what was written into the scratch, which is valid until that is
// used again.
func (c *checker) scratched() []byte {
	c.mem.fail(c.scratch.Err())
	return c.scratch.Bytes()
}

// document checks everything but whether the fields of one name go together,
// which takes work that grows with what the fragments expand to. Its error is
// a *graphql.Error or the budget's.
func (c *checker) document() error {
	def := c.o.Definition
	root := c.schema.roots[def.Type]
	if root == "" {
		return c.refuse(def.Offset, messageNoRoot)
	}
	n := len(def.Variables)
	if !c.mem.take(mapSize[string, *variable](n) + jsonval.ListSize[variable](n) + mapSize[string, bool](len(c.o.Fragments))) {
		return c.mem.failure()
	}
	c.variables, c.fragments = make(map[string]*variable, n), make(map[string]bool, len(c.o.Fragments))
	variables := make([]variable, n)
	for i := range def.Variables {
		v := &def.Variables[i]
		if t := c.schema.types[v.Type.Named()]; t == nil || t.composite() {
			return c.refuse(v.Offset, messageVariableType)
		}
		if v.Default != nil {
			if err := c.value(v.Default, v.Type, false); err != nil {
				return err
			}
		}
		if err := c.directives(v.Directives, locationVariableDefinition); err != nil {
			return err
		}
		variables[i].def = v
		c.variables[v.Name] = &variables[i]
	}
	if err := c.directives(def.Directives, strings.ToUpper(string(def.Type))); err != nil {
		return err
	}
	if def.Type == syntax.Subscription {
		if err := c.oneRoot(def); err != nil {
			return err
		}
	}
	if err := c.selections(root, def.Selections); err != nil {
		return err
	}
	for i := range def.Variables {
		if v := &def.Variables[i]; !c.variables[v.Name].used {
			return c.refuse(v.Offset, messageUnused)
		}
	}
	return nil
}

// oneRoot checks that the subscription def selects one field, always the
// same one.
func (c *checker) oneRoot(def *syntax.Operation) error {
	var key string
	size := mapSize[string, bool](len(c.o.Fragments))
	if !c.mem.take(size) {
		return c.mem.failure()
	}
	defer c.mem.Release(size)
	seen := make(map[string]bool, len(c.o.Fragments))
	var visit func(ss []syntax.Selection) error
	visit = func(ss []syntax.Selection) error {
		for i := range ss {
			s := &ss[i]
			if syntax.FindDirective(s.Directives, "skip") != nil || syntax.FindDirective(s.Directives, "include") != nil {
				return c.refuse(s.Offset, messageConditionalRoot)
			}
			under := s.Selections
			switch s.Kind {
			case syntax.Field:
				if key != "" && key != s.ResponseKey() || strings.HasPrefix(s.Name, "__") {
					return c.refuse(s.Offset, messageOneRoot)
				}
				key = s.ResponseKey()
				continue
			case syntax.Spread:
				if seen[s.Name] {
					continue
				}
				seen[s.Name] = true
				under = c.o.Fragment(s.Name).Selections
			default:
			}
			if err := visit(under); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(def.Selections)
}

// selections checks a selection set on the type called on.
func (c *checker) selections(on string, ss []syntax.Selection) error {
	for i := range ss {
		s := &ss[i]
		var err error
		switch s.Kind {
		case syntax.Field:
			err = c.field(on, s)
		case syntax.Spread:
			err = c.spread(on, s)
		default:
			err = c.inline(on, s)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// inline checks an inline fragment where the type called on is.
func (c *checker) inline(on string, s *syntax.Selection) error {
	to := on
	if s.Name != "" {
		to = s.Name
		if err := c.condition(on, to, s.Offset); err != nil {
			return err
		}
	}
	if err := c.directives(s.Directives, locationInlineFragment); err != nil {
		return err
	}
	return c.selections(to, s.Selections)
}

// spread checks a spread where the type called on is, and the fragment it
// names unless that was checked before.
func (c *checker) spread(on string, s *syntax.Selection) error {
	f := c.o.Fragment(s.Name)
	if t := c.schema.types[f.On]; t == nil || !t.composite() {
		return c.refuse(f.Offset, messageFragmentType)
	}
	if err := c.condition(on, f.On, s.Offset); err != nil {
		return err
	}
	if err := c.directives(s.Directives, locationFragmentSpread); err != nil {
		return err
	}
	if c.fragments[s.Name] {
		return nil
	}
	c.fragments[s.Name] = true
	if err := c.directives(f.Directives, locationFragmentDefinition); err != nil {
		return err
	}
	return c.selections(f.On, f.Selections)
}

// condition checks that a fragment on the type called to can stand where the
// type called on is.
func (c *checker) condition(on, to string, off int) error {
	t := c.schema.types[to]
	if t == nil || !t.composite() {
		return c.refuse(off, messageFragmentType)
	}
	if !t.overlap(c.schema.types[on]) {
		return c.refuse(off, messageFragmentApart)
	}
	return nil
}

// field checks a field of the type called on.
func (c *checker) field(on string, s *syntax.Selection) error {
	f := c.schema.field(on, s.Name)
	if f == nil {
		return c.refuse(s.Offset, messageNoField)
	}
	if err := c.arguments(s.Arguments, f.Arguments, s.Offset); err != nil {
		return err
	}
	if err := c.directives(s.Directives, locationField); err != nil {
		return err
	}
	under := f.Type.Named()
	switch composite := c.schema.types[under].composite(); {
	case composite && len(s.Selections) == 0:
		return c.refuse(s.Offset, messageNoSelection)
	case !composite && len(s.Selections) > 0:
		return c.refuse(s.Offset, messageLeaf)
	case !composite:
		return nil
	default:
		return c.selections(under, s.Selections)
	}
}

// directives checks the directives that stand at one place of the kind
// location.
func (c *checker) directives(ds []syntax.Directive, location string) error {
	for i := range ds {
		d := &ds[i]
		def := c.schema.directive(d.Name)
		switch {
		case def == nil:
			return c.refuse(d.Offset, messageDirective)
		case !takes(def, location):
			return c.refuse(d.Offset, messageDirectivePlace)
		case !def.Repeatable && syntax.FindDirective(ds, d.Name) != d:
			return c.refuse(d.Offset, messageDirectiveTwice)
		default:
		}
		if err := c.arguments(d.Arguments, def.Arguments, d.Offset); err != nil {
			return err
		}
	}
	return nil
}

// takes reports whether the directive d can stand at location.
func takes(d *syntax.Definition, location string) bool {
	for _, l := range d.Locations {
		if l == location {
			return true
		}
	}
	return false
}

// arguments checks the arguments given at the byte offset off against those
// that the schema defines there.
func (c *checker) arguments(given []syntax.Argument, defined []syntax.FieldDefinition, off int) error {
	for i := range given {
		a := &given[i]
		def := argument(defined, a.Name)
		if def == nil {
			return c.refuse(a.Offset, messageArgument)
		}
		if err := c.value(&a.Value, def.Type, def.Default != nil); err != nil {
			return err
		}
	}
	for i := range defined {
		if d := &defined[i]; required(d) && !gives(given, d.Name) {
			return c.refuse(off, messageNoArgument)
		}
	}
	return nil
}

// argument returns the definition of the argument called name, or nil.
func argument(ds []syntax.FieldDefinition, name string) *syntax.FieldDefinition {
	for i := range ds {
		if ds[i].Name == name {
			return &ds[i]
		}
	}
	return nil
}

// gives reports whether an argument called name is among as.
func gives(as []syntax.Argument, name string) bool {
	for i := range as {
		if as[i].Name == name {
			return true
		}
	}
	return false
}

// required reports whether an argument or input field cannot be left out.
func required(d *syntax.FieldDefinition) bool { return d.Type.NonNull && d.Default == nil }

// value checks that v, a value or a variable, can stand where the schema
// takes one of type t. optional says that the place has a default value of
// its own. A nil t takes anything, as what lies within a scalar of the graph
// does.
func (c *checker) value(v *syntax.Value, t *syntax.Type, optional bool) error {
	switch {
	case v.Kind == syntax.VariableValue:
		return c.use(v, t, optional)
	case t == nil:
		return c.within(v)
	case v.Kind == syntax.NullValue:
		if t.NonNull {
			return c.refuse(v.Offset, messageNull)
		}
		return nil
	case t.Elem != nil && v.Kind == syntax.ListValue:
		for i := range v.List {
			if err := c.value(&v.List[i], t.Elem, false); err != nil {
				return err
			}
		}
		return nil
	case t.Elem != nil:
		// One value stands for the list of it.
		return c.value(v, t.Elem, false)
	default:
	}
	switch named := c.schema.types[t.Name]; named.def.Kind {
	case syntax.InputDefinition:
		return c.object(v, named)
	case syntax.EnumDefinition:
		if v.Kind != syntax.EnumValue || !named.values[v.Text] {
			return c.refuse(v.Offset, messageEnum)
		}
		return nil
	default:
		if !builtin(t.Name) {
			return c.within(v)
		}
		if message := scalar(v, t.Name); message != "" {
			return c.refuse(v.Offset, message)
		}
		return nil
	}
}

// within checks the variables that lie within v.
func (c *checker) within(v *syntax.Value) error {
	for i := range v.List {
		if err := c.value(&v.List[i], nil, false); err != nil {
			return err
		}
	}
	for i := range v.Fields {
		if err := c.value(&v.Fields[i].Value, nil, false); err != nil {
			return err
		}
	}
	return nil
}

// use checks the use v of a variable where the schema takes a value of type
// t.
func (c *checker) use(v *syntax.Value, t *syntax.Type, optional bool) error {
	of := c.variables[v.Text]
	if of == nil {
		return c.refuse(v.Offset, messageUndeclared)
	}
	of.used = true
	if t == nil {
		return nil
	}
	if t.NonNull && !of.def.Type.NonNull {
		if d := of.def.Default; !optional && (d == nil || d.Kind == syntax.NullValue) {
			return c.refuse(v.Offset, messagePosition)
		}
		t = &syntax.Type{Name: t.Name, Elem: t.Elem}
	}
	if !fits(of.def.Type, t) {
		return c.refuse(v.Offset, messagePosition)
	}
	return nil
}

// fits reports whether each value of the type v is one of the type t.
func fits(v, t *syntax.Type) bool {
	switch {
	case t.NonNull && !v.NonNull, (t.Elem == nil) != (v.Elem == nil):
		return false
	case t.Elem != nil:
		return fits(v.Elem, t.Elem)
	default:
		return v.Name == t.Name
	}
}

// object checks an input object of the type t.
func (c *checker) object(v *syntax.Value, t *typ) error {
	if v.Kind != syntax.ObjectValue {
		return c.refuse(v.Offset, messageObject)
	}
	given := 0
	for i := range v.Fields {
		f := &v.Fields[i]
		def := t.fields[f.Name]
		if def == nil {
			return c.refuse(f.Offset, messageInputField)
		}
		if required(def) {
			given++
		}
		if err := c.value(&f.Value, def.Type, def.Default != nil); err != nil {
			return err
		}
	}
	if given < t.required {
		return c.refuse(v.Offset, messageNoInputField)
	}
	if !t.oneOf {
		return nil
	}
	if len(v.Fields) != 1 || v.Fields[0].Value.Kind == syntax.NullValue {
		return c.refuse(v.Offset, messageOneOf)
	}
	if one := &v.Fields[0].Value; one.Kind == syntax.VariableValue && !c.variables[one.Text].def.Type.NonNull {
		return c.refuse(one.Offset, messagePosition)
	}
	return nil
}

// scalar returns why v, which is neither null nor a variable, is no value of
// the scalar of GraphQL called name, or the empty string if it is one.
func scalar(v *syntax.Value, name string) string {
	switch name {
	case "Int":
		if v.Kind != syntax.IntValue {
			return messageInt
		}
		if n, ok := jsonval.Integer(v.Text); !ok || n < math.MinInt32 || n > math.MaxInt32 {
			return messageInt
		}
	case "Float":
		if v.Kind != syntax.IntValue && v.Kind != syntax.FloatValue || !finite(v.Text) {
			return messageFloat
		}
	case "String":
		if v.Kind != syntax.StringValue {
			return messageString
		}
	case "Boolean":
		if v.Kind != syntax.BooleanValue {
			return messageBoolean
		}
	default:
		if v.Kind != syntax.StringValue && v.Kind != syntax.IntValue {
			return messageID
		}
	}
	return ""
}

// finite reports whether the number that text writes is one of 64 bits.
func finite[T ~string | ~[]byte](text T) bool {
	_, ok := jsonval.Double(text)
	return ok
}
