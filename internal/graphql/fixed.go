// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"cmp"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Fixed is the one operation that a Route runs for every request, which its
// graphql.operation holds (docs/architecture/07-multi-protocol.md "Fixed
// operations"). It is read by any number of goroutines and never changes.
type Fixed struct {
	operation *Operation
	// head is the request body up to its variables.
	head []byte
}

// ParseFixed reads the document of a fixed operation: one query or mutation,
// with the fragments it spreads, that uses no variable it does not declare.
// Its error is an *Error; which limits the operation keeps is for the caller
// to check.
func ParseFixed(document string) (*Fixed, error) {
	d, err := syntax.ParseExecutable(document, MaxTokens)
	if err != nil {
		return nil, syntaxError(document, err)
	}
	if len(d.Operations) > 1 {
		return nil, refusal(document, d.Operations[1].Offset, "the document has more than one operation")
	}
	def, err := selectOperation(d, "")
	if err != nil {
		return nil, err
	}
	if def.Type == syntax.Subscription {
		return nil, refusal(document, def.Offset, "the operation is a subscription: a fixed operation is a query or a mutation")
	}
	o, err := newOperation(newSizer(d), def)
	if err != nil {
		return nil, err
	}
	f := &Fixed{operation: o}
	if at := f.undeclared(); at >= 0 {
		return nil, refusal(document, at, "the operation uses a variable that it does not declare")
	}
	f.head = append(f.head, `{"query":`...)
	f.head = appendJSON(f.head, o.Text())
	if o.Name() != "" {
		f.head = append(f.head, `,"operationName":`...)
		f.head = appendJSON(f.head, o.Name())
	}
	return f, nil
}

// Operation returns the operation, whose request has no variables of its
// own.
func (f *Fixed) Operation() *Operation { return f.operation }

// Mutates reports whether the operation is a mutation, which changes something for
// each request that runs it, whatever the method of that.
func (f *Fixed) Mutates() bool { return f.operation.Definition.Type == syntax.Mutation }

// Declares reports whether the operation declares the variable name.
func (f *Fixed) Declares(name string) bool {
	for i := range f.operation.Definition.Variables {
		if f.operation.Definition.Variables[i].Name == name {
			return true
		}
	}
	return false
}

// Required returns the names of the variables without which the operation
// does not run, in their order: those of a non-null type without a default
// value.
func (f *Fixed) Required() []string {
	var names []string
	for i := range f.operation.Definition.Variables {
		if v := &f.operation.Definition.Variables[i]; v.Type.NonNull && v.Default == nil {
			names = append(names, v.Name)
		}
	}
	return names
}

// Miss is the first segment of a target that names nothing in any result of a
// fixed operation.
type Miss struct {
	// At is the place of the segment in the target.
	At int
	// In is the type of the value above the segment, where the two do not fit: a name
	// in a list, "*" or a number in an object, and either in a value that has nothing
	// in it. It is nil for a segment that the document alone shows to be wrong, since
	// it selects no such field there.
	In *syntax.Type
	// Keys are the response keys that the document selects in that value, none in a
	// list and in a value that has nothing in it.
	Keys []string
}

// Miss returns the first segment of target that names nothing in any result of the
// operation, or nil without one. A segment is the response key of a field that the
// document selects, or "*" or a number for the elements of a list, as in ReadResult.
//
// types says which fields are lists, and which have nothing in them. With nil, and
// where the document does not fit the types, everything passes that the document leaves
// open: an element of any field, which may be a list, and all that stands in a field
// without selections, which may be a scalar that holds an object.
func (f *Fixed) Miss(target jsonval.DotPath, types Types) *Miss {
	root := selected{fields: f.operation.Definition.Selections}
	if types != nil {
		root.on = types.RootType(f.operation.Type())
	}
	at := part{sets: []selected{root}}
	for i, seg := range target {
		_, number := seg.Index()
		element := seg.Star || number
		switch {
		case at.typ != nil && at.typ.Elem != nil:
			if !element {
				return &Miss{At: i, In: at.typ}
			}
			at.typ = at.typ.Elem
		case element && at.typ == nil && i > 0:
			// It is not known whether this is a list.
		case at.plain:
			return &Miss{At: i, In: at.typ}
		case at.sets == nil:
			return nil
		case element:
			return &Miss{At: i, In: at.typ, Keys: f.keys(at.sets)}
		default:
			next, ok := f.under(at.sets, seg.Name, types)
			if !ok {
				return &Miss{At: i, Keys: f.keys(at.sets)}
			}
			at = next
		}
	}
	return nil
}

// part is what the first segments of a target name: a value of the result.
type part struct {
	// typ is the type of the value, nil where it is not known.
	typ *syntax.Type
	// plain is set where typ, without its lists, has nothing in its values.
	plain bool
	// sets are what the document selects in the value or, in a list, in what it holds,
	// and nil for a field without selections.
	sets []selected
}

// selected is a selection set on the type called on, which is empty where the type
// is not known.
type selected struct {
	on     string
	fields []syntax.Selection
}

// under returns the value at the response key key of an object that sets select in, and
// false where no field of them has this key. In a valid document all fields with one key
// are alike: they have as many lists, of objects or of the same scalar or enum. So the
// type of the first one stands for all, and fields that are not alike have none.
func (f *Fixed) under(sets []selected, key string, types Types) (p part, found bool) {
	leaf := false
	f.fields(sets, func(on string, s *syntax.Selection) {
		if s.ResponseKey() != key {
			return
		}
		t, plain := fieldType(types, on, s)
		if !found {
			p.typ, p.plain = t, plain
		} else if p.plain != plain || !sameLists(p.typ, t) {
			p.typ, p.plain = nil, false
		}
		in := selected{fields: s.Selections}
		if t != nil {
			in.on = t.Named()
		}
		p.sets = append(p.sets, in)
		found, leaf = true, leaf || len(s.Selections) == 0
	})
	if leaf {
		p.sets = nil
	}
	return p, found
}

// fieldType returns the type of s, a field on the type called on, and whether that has
// nothing in its values, or nil where types does not know the field or the document
// selects something in such a value.
func fieldType(types Types, on string, s *syntax.Selection) (t *syntax.Type, plain bool) {
	if types == nil {
		return nil, false
	}
	if t = types.FieldType(on, s.Name); t == nil {
		return nil, false
	}
	if plain = types.PlainType(t.Named()); plain && len(s.Selections) > 0 {
		return nil, false
	}
	return t, plain
}

// sameLists reports whether a and b have as many lists, or are both nil.
func sameLists(a, b *syntax.Type) bool {
	for a != nil && b != nil {
		a, b = a.Elem, b.Elem
	}
	return a == b
}

// fields calls visit for each field of the selection sets with the name of the type
// that it is a field of, those of their fragments included. A fragment that they
// spread in several places counts once.
func (f *Fixed) fields(sets []selected, visit func(on string, s *syntax.Selection)) {
	seen := map[string]bool{}
	var walk func(on string, ss []syntax.Selection)
	walk = func(on string, ss []syntax.Selection) {
		for i := range ss {
			s := &ss[i]
			switch {
			case s.Kind == syntax.Field:
				visit(on, s)
			case s.Kind != syntax.Spread:
				walk(cmp.Or(s.Name, on), s.Selections)
			case !seen[s.Name]:
				seen[s.Name] = true
				fragment := f.operation.Fragment(s.Name)
				walk(fragment.On, fragment.Selections)
			default:
			}
		}
	}
	for _, set := range sets {
		walk(set.on, set.fields)
	}
}

// keys returns the response keys of the fields of the selection sets, each once.
func (f *Fixed) keys(sets []selected) []string {
	var keys []string
	seen := map[string]bool{}
	f.fields(sets, func(_ string, s *syntax.Selection) {
		if key := s.ResponseKey(); !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	})
	return keys
}

// undeclared returns the offset of the first use of a variable that the
// operation does not declare, or -1.
func (f *Fixed) undeclared() int {
	o := f.operation
	var value func(v *syntax.Value) int
	arguments := func(as []syntax.Argument) int {
		for i := range as {
			if at := value(&as[i].Value); at >= 0 {
				return at
			}
		}
		return -1
	}
	value = func(v *syntax.Value) int {
		if v.Kind == syntax.VariableValue && !f.Declares(v.Text) {
			return v.Offset
		}
		for i := range v.List {
			if at := value(&v.List[i]); at >= 0 {
				return at
			}
		}
		return arguments(v.Fields)
	}
	directives := func(ds []syntax.Directive) int {
		for i := range ds {
			if at := arguments(ds[i].Arguments); at >= 0 {
				return at
			}
		}
		return -1
	}
	var selections func(ss []syntax.Selection) int
	selections = func(ss []syntax.Selection) int {
		for i := range ss {
			s := &ss[i]
			for _, at := range [...]int{arguments(s.Arguments), directives(s.Directives), selections(s.Selections)} {
				if at >= 0 {
					return at
				}
			}
		}
		return -1
	}
	if at := directives(o.Definition.Directives); at >= 0 {
		return at
	}
	if at := selections(o.Definition.Selections); at >= 0 {
		return at
	}
	for _, fr := range o.Fragments {
		if at := directives(fr.Directives); at >= 0 {
			return at
		}
		if at := selections(fr.Selections); at >= 0 {
			return at
		}
	}
	return -1
}

// WriteRequest writes the body of the POST that runs the operation to t. variables
// writes the JSON object of its variables there, so that nobody holds their text
// twice. Without it the operation runs with the defaults of its document.
func (f *Fixed) WriteRequest(t *jsonval.Buffer, variables func(t *jsonval.Buffer)) {
	t.Append(f.head)
	t.AppendText(`,"variables":`)
	if variables == nil {
		t.AppendText("{}")
	} else {
		variables(t)
	}
	t.AppendByte('}')
}

// Result is what a fixed operation answers its client with.
type Result struct {
	// Value is the JSON text of the answer: a part of the result's bytes, null,
	// or, for a target with a "*", a list of its own that is no longer than they
	// are.
	Value []byte
	// Held is what stays reserved for a text of its own, until whoever has the
	// Value lets go of it.
	Held int64
	// Partial is set for a value beside errors, of which the client learns
	// in ruralz-partial.
	Partial bool
}

// The messages for an answer to an operation that is no GraphQL result.
const (
	messageResultStrict = "the answer to the operation is not strict JSON"
	messageNoResult     = "the answer to the operation is no GraphQL result: it has neither data nor errors"
)

// ReadResult reads the GraphQL result body and returns the value at target
// in its data, or all of data for a nil target. Its error is an *Error of
// CodeResult for a body that is no GraphQL result, and for one that holds
// errors and at target null or nothing.
//
// A "*" in target stands for every element of a list, and the value is then
// one list of what the elements have, without those that have nothing. A
// result without errors may have null, or a null above target: the answer is
// null.
//
// What it takes beside the body is reserved in m first, whose error is returned as
// it is; a nil m reserves nothing.
func ReadResult(body []byte, target jsonval.DotPath, m Memory) (Result, error) {
	p := picker{body: body, s: jsonval.NewScanner(body, jsonval.ScanOptions{Budget: m}), star: target.HasStar()}
	p.list.Reset(m, 0)
	defer p.list.Drop()
	data, failed, err := p.result(target)
	p.s.Reset(nil, jsonval.ScanOptions{})
	if err != nil {
		var broken *jsonval.Error
		if !errors.As(err, &broken) {
			return Result{}, err
		}
		return Result{}, &Error{Code: CodeResult, Message: messageResultStrict, Cause: err}
	}
	if !data && !failed {
		return Result{}, &Error{Code: CodeResult, Message: messageNoResult}
	}
	r := Result{Value: p.value, Partial: failed}
	if p.listed {
		p.list.AppendByte(']')
		if r.Value, r.Held, err = p.list.Take(); err != nil {
			return Result{}, err
		}
	}
	switch null := r.Value == nil || string(r.Value) == "null"; {
	case failed && null:
		return Result{}, &Error{Code: CodeResult, Message: "the result of the operation has errors, and no value at the target"}
	case null:
		return Result{Value: []byte("null")}, nil
	default:
		return r, nil
	}
}

// picker reads a GraphQL result in one pass and keeps what a dot path names
// in its data.
type picker struct {
	body []byte
	s    *jsonval.Scanner
	// value is the text that a path without a "*" names, nil for nothing.
	value []byte
	// star is set for a path with a "*". listed is once that met a list, and list
	// is then the text of the list of what the path names, but for its end.
	star   bool
	listed bool
	list   jsonval.Buffer
}

// result reads the whole body, and reports whether it has the member data,
// whose values at target it keeps, and errors: a member errors that is
// neither null nor an empty list. A body that is no object has neither. Its
// error is the scanner's.
func (p *picker) result(target jsonval.DotPath) (data, failed bool, err error) {
	open, err := p.s.Next()
	if err != nil {
		return false, false, err
	}
	if open.Kind != jsonval.KindObjectStart {
		if err := skipValue(p.s, open); err != nil {
			return false, false, err
		}
		return false, false, afterEnd(p.s)
	}
	for {
		name, err := p.s.Next()
		if err != nil {
			return false, false, err
		}
		if name.Kind == jsonval.KindObjectEnd {
			return data, failed, afterEnd(p.s)
		}
		v, err := p.s.Next()
		if err != nil {
			return false, false, err
		}
		switch {
		case p.named(name, "data"):
			data = true
			err = p.pick(v, target)
		case p.named(name, "errors"):
			failed, err = p.errors(v)
		default:
			err = skipValue(p.s, v)
		}
		if err != nil {
			return false, false, err
		}
	}
}

// named reports whether t, the name of a member, is s.
func (p *picker) named(t jsonval.Token, s string) bool {
	return jsonval.TextIs(p.body[t.Offset+1:t.End-1], s)
}

// errors reads the member errors, whose first token is t, and reports
// whether it holds one.
func (p *picker) errors(t jsonval.Token) (bool, error) {
	if t.Kind != jsonval.KindArrayStart {
		return t.Kind != jsonval.KindNull, skipValue(p.s, t)
	}
	tokens := 0
	for outside := p.s.Depth() - 1; p.s.Depth() > outside; tokens++ {
		if _, err := p.s.Next(); err != nil {
			return false, err
		}
	}
	// The one token of an empty list is its end.
	return tokens > 1, nil
}

// pick reads the value whose first token is t and keeps what target names in
// it: a segment names a member of an object or, when numeric, an element of
// a list, and "*" every element of one. Nothing is there under any other
// value.
func (p *picker) pick(t jsonval.Token, target jsonval.DotPath) error {
	if len(target) == 0 {
		if err := skipValue(p.s, t); err != nil {
			return err
		}
		return p.keep(p.body[t.Offset:p.s.Offset()])
	}
	seg, rest := target[0], target[1:]
	index, numeric := seg.Index()
	switch {
	case t.Kind == jsonval.KindObjectStart && !seg.Star:
	case t.Kind == jsonval.KindArrayStart && (seg.Star || numeric):
		if seg.Star && !p.listed {
			p.listed = true
			p.list.AppendByte('[')
		}
	default:
		return skipValue(p.s, t)
	}
	for i := 0; ; i++ {
		v, err := p.s.Next()
		if err != nil {
			return err
		}
		here := seg.Star || i == index
		switch v.Kind {
		case jsonval.KindObjectEnd, jsonval.KindArrayEnd:
			return nil
		case jsonval.KindName:
			here = p.named(v, seg.Name)
			if v, err = p.s.Next(); err != nil {
				return err
			}
		default:
		}
		if here {
			err = p.pick(v, rest)
		} else {
			err = skipValue(p.s, v)
		}
		if err != nil {
			return err
		}
	}
}

// keep keeps text, a value that the path names. Its error is that of the memory.
func (p *picker) keep(text []byte) error {
	if !p.star {
		p.value = text
		return nil
	}
	if len(p.list.Bytes()) > len("[") {
		p.list.AppendByte(',')
	}
	p.list.Append(text)
	return p.list.Err()
}
