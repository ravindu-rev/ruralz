// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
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

// Unselected returns the place in target of the first segment that names nothing
// of what the document selects, with the response keys that stand there, or -1.
// A segment is a response key, or "*" or a number for the elements of a list, as
// in ReadResult. What the document leaves open passes: an element of any field,
// which may be a list, and everything in a field without selections, which may be
// a scalar that holds an object.
func (f *Fixed) Unselected(target jsonval.DotPath) (at int, keys []string) {
	sets := [][]syntax.Selection{f.operation.Definition.Selections}
	for i, seg := range target {
		if _, number := seg.Index(); i > 0 && (seg.Star || number) {
			continue
		}
		var under [][]syntax.Selection
		leaf := false
		f.fields(sets, func(s *syntax.Selection) {
			if !seg.Star && s.ResponseKey() == seg.Name {
				under, leaf = append(under, s.Selections), leaf || len(s.Selections) == 0
			}
		})
		switch {
		case leaf:
			return -1, nil
		case len(under) == 0:
			return i, f.keys(sets)
		default:
			sets = under
		}
	}
	return -1, nil
}

// fields calls visit for each field of the selection sets, those of their
// fragments included. A fragment that they spread in several places counts once.
func (f *Fixed) fields(sets [][]syntax.Selection, visit func(s *syntax.Selection)) {
	seen := map[string]bool{}
	var walk func(ss []syntax.Selection)
	walk = func(ss []syntax.Selection) {
		for i := range ss {
			s := &ss[i]
			switch {
			case s.Kind == syntax.Field:
				visit(s)
			case s.Kind != syntax.Spread:
				walk(s.Selections)
			case !seen[s.Name]:
				seen[s.Name] = true
				walk(f.operation.Fragment(s.Name).Selections)
			default:
			}
		}
	}
	for _, ss := range sets {
		walk(ss)
	}
}

// keys returns the response keys of the fields of the selection sets, each once.
func (f *Fixed) keys(sets [][]syntax.Selection) []string {
	var keys []string
	seen := map[string]bool{}
	f.fields(sets, func(s *syntax.Selection) {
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
