// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"slices"

	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/overloads"

	"github.com/ravindu-rev/ruralz/internal/cel/celtypes"
	"github.com/ravindu-rev/ruralz/internal/expr"
)

// readWalker finds what a checked expression reads of request (expr.Refs.Reads). It knows
// request by its type, so a local of that name is no request.
type readWalker struct {
	a     *ast.AST
	reads []expr.Read
}

// spot is a place in the request: a part of it, and the constant names that lead there. from
// is the expression that gives the request.
type spot struct {
	part  expr.Part
	names []string
	from  ast.Expr
}

// readsOf returns what the checked expression a reads of request.
func readsOf(a *ast.AST) []expr.Read {
	w := readWalker{a: a}
	w.walk(a.Expr(), expr.AsResult, true)
	return expr.SortReads(w.reads)
}

// walk finds the reads of e, whose value is used as as. always is set when the program runs
// e whatever the request has, and fails where e does.
func (w *readWalker) walk(e ast.Expr, as expr.ReadAs, always bool) {
	e = withoutDyn(e)
	if s, ok := w.spot(e); ok {
		w.read(s, as, always)
		return
	}
	if w.isRequest(e) {
		// Passed on whole: what becomes of it is not known.
		for _, p := range [...]expr.Part{expr.PartPath, expr.PartQuery, expr.PartHeaders, expr.PartBody} {
			w.add(p, nil, expr.AsValue, always)
		}
	}
	switch e.Kind() {
	case ast.SelectKind:
		if sel := e.AsSelect(); sel.IsTestOnly() {
			w.presence(sel.Operand(), sel.FieldName(), always)
		} else {
			w.source(sel.Operand(), always)
		}
	case ast.CallKind:
		w.call(e.AsCall(), as, always)
	case ast.ComprehensionKind:
		c := e.AsComprehension()
		w.walk(c.IterRange(), expr.AsValue, always)
		w.walk(c.AccuInit(), expr.AsValue, always)
		// There may be nothing to iterate over.
		w.walk(c.LoopCondition(), expr.AsValue, false)
		w.walk(c.LoopStep(), expr.AsValue, false)
		w.walk(c.Result(), expr.AsValue, always)
	case ast.ListKind:
		for _, item := range e.AsList().Elements() {
			w.walk(item, expr.AsValue, always)
		}
	case ast.MapKind:
		for _, entry := range e.AsMap().Entries() {
			w.walk(entry.AsMapEntry().Key(), expr.AsValue, always)
			w.walk(entry.AsMapEntry().Value(), expr.AsValue, always)
		}
	case ast.StructKind:
		for _, f := range e.AsStruct().Fields() {
			w.walk(f.AsStructField().Value(), expr.AsValue, always)
		}
	default:
	}
}

// call finds the reads of the call c, whose result is used as as.
func (w *readWalker) call(c ast.CallExpr, as expr.ReadAs, always bool) {
	args, use := c.Args(), expr.AsValue
	if c.IsMemberFunction() {
		w.walk(c.Target(), use, always)
	}
	switch fn := c.FunctionName(); {
	case fn == operators.Conditional && len(args) == 3:
		w.walk(args[0], use, always)
		w.either(args[1:], as, always)
		return
	case fn == operators.LogicalAnd, fn == operators.LogicalOr:
		w.either(args, use, always)
		return
	case (fn == operators.In || fn == operators.OldIn) && len(args) == 2:
		w.membership(args[0], args[1], always)
		return
	case (fn == operators.Equals || fn == operators.NotEquals) && slices.ContainsFunc(args, isNull):
		if slices.ContainsFunc(args, w.isBody) {
			// Whether there is a body.
			w.add(expr.PartBody, nil, expr.AsPresence, false)
			return
		}
	case len(args) == 1 && !c.IsMemberFunction():
		use = conversion(fn)
	}
	for _, a := range args {
		w.walk(a, use, always)
	}
}

// conversion returns what the function fn does with its one argument.
func conversion(fn string) expr.ReadAs {
	switch fn {
	case overloads.TypeConvertInt:
		return expr.AsInt
	case overloads.TypeConvertUint:
		return expr.AsUint
	case overloads.TypeConvertDouble:
		return expr.AsDouble
	case overloads.TypeConvertBool:
		return expr.AsBool
	default:
		return expr.AsValue
	}
}

// either finds the reads of operands that do not all have to succeed: the branches of a
// ?:, one of which runs, and the operands of && and ||, where one may decide although
// another fails. Of what they read always, only that which each of them does is read
// always.
func (w *readWalker) either(operands []ast.Expr, as expr.ReadAs, always bool) {
	from := len(w.reads)
	var common []expr.Read
	for i, o := range operands {
		start := len(w.reads)
		w.walk(o, as, always)
		var own []expr.Read
		for _, r := range w.reads[start:] {
			if r.Always && (i == 0 || holdsSpot(common, r)) {
				own = append(own, r)
			}
		}
		common = own
	}
	for i := range w.reads[from:] {
		r := &w.reads[from+i]
		r.Always = r.Always && holdsSpot(common, *r)
	}
}

// holdsSpot reports whether one of reads reads the place that r does.
func holdsSpot(reads []expr.Read, r expr.Read) bool {
	return slices.ContainsFunc(reads, func(o expr.Read) bool { return o.Part == r.Part && slices.Equal(o.Names, r.Names) })
}

// membership finds the reads of item in container.
func (w *readWalker) membership(item, container ast.Expr, always bool) {
	w.walk(item, expr.AsValue, always)
	s, ok := w.spot(container)
	name, constant := stringLiteral(item)
	switch {
	case !ok || !constant:
		w.walk(container, expr.AsValue, always)
	case s.part == expr.PartBody:
		w.read(s, expr.AsContainer, always)
		w.add(s.part, append(s.names, name), expr.AsMember, false)
	default:
		s.names = append(s.names, name)
		w.read(s, expr.AsPresence, false)
	}
}

// presence finds the reads of has(e.field).
func (w *readWalker) presence(e ast.Expr, field string, always bool) {
	e = withoutDyn(e)
	s, ok := w.spot(e)
	switch part, is := partOf(field); {
	case ok:
		if len(s.names) > 0 {
			// The objects around a member have to be there to ask for it.
			w.add(s.part, s.names, expr.AsObject, always)
		}
		s.names = append(s.names, field)
		w.read(s, expr.AsPresence, false)
	case w.isRequest(e) && is:
		w.read(spot{part: part, from: e}, expr.AsPresence, false)
	default:
		w.source(e, always)
	}
}

// source finds the reads of e, of which a field is selected.
func (w *readWalker) source(e ast.Expr, always bool) {
	if e = withoutDyn(e); e.Kind() == ast.IdentKind && w.isRequest(e) {
		// A field that the client does not choose by a name, such as request.method.
		return
	}
	w.walk(e, expr.AsValue, always)
}

// spot returns the place in the request that e reads, when constant names lead there.
func (w *readWalker) spot(e ast.Expr) (s spot, ok bool) {
	e = withoutDyn(e)
	switch e.Kind() {
	case ast.SelectKind:
		sel := e.AsSelect()
		if sel.IsTestOnly() {
			return spot{}, false
		}
		if from := withoutDyn(sel.Operand()); w.isRequest(from) {
			part, ok := partOf(sel.FieldName())
			return spot{part: part, from: from}, ok
		}
		s, ok = w.spot(sel.Operand())
		s.names = append(s.names, sel.FieldName())
	case ast.CallKind:
		c := e.AsCall()
		if c.FunctionName() != operators.Index || len(c.Args()) != 2 {
			return spot{}, false
		}
		name, constant := stringLiteral(c.Args()[1])
		if !constant {
			return spot{}, false
		}
		s, ok = w.spot(c.Args()[0])
		s.names = append(s.names, name)
	default:
	}
	return s, ok
}

// read records that the program reads s.
func (w *readWalker) read(s spot, as expr.ReadAs, always bool) {
	w.add(s.part, s.names, as, always)
	w.source(s.from, always)
}

// add records a read.
func (w *readWalker) add(p expr.Part, names []string, as expr.ReadAs, always bool) {
	w.reads = append(w.reads, expr.Read{Part: p, Names: slices.Clone(names), As: as, Always: always})
}

// isRequest reports whether e gives the request.
func (w *readWalker) isRequest(e ast.Expr) bool {
	return isObject(w.a.GetType(e.ID()), celtypes.TypeRequest)
}

// isBody reports whether e is request.body itself.
func (w *readWalker) isBody(e ast.Expr) bool {
	s, ok := w.spot(e)
	return ok && s.part == expr.PartBody && len(s.names) == 0
}

// partOf returns the part of a request that a field of request is.
func partOf(field string) (expr.Part, bool) {
	switch field {
	case "pathParams", "rawPathParams":
		return expr.PartPath, true
	case "query":
		return expr.PartQuery, true
	case "headers":
		return expr.PartHeaders, true
	case "body":
		return expr.PartBody, true
	default:
		return 0, false
	}
}

// withoutDyn returns e without the calls of dyn around it, which change nothing but its
// type.
func withoutDyn(e ast.Expr) ast.Expr {
	for e.Kind() == ast.CallKind {
		c := e.AsCall()
		if c.FunctionName() != overloads.TypeConvertDyn || c.IsMemberFunction() || len(c.Args()) != 1 {
			break
		}
		e = c.Args()[0]
	}
	return e
}
