// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"errors"
	"maps"

	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"

	"github.com/ravindu-rev/ruralz/internal/cel/celtypes"
	"github.com/ravindu-rev/ruralz/internal/expr"
)

// Residency returns what src, the when of an AIModel candidate, has to do
// with data residency. It reads the checked tree and never the text, so
// parentheses and spelling change nothing (docs/reference/01-cli-and-api-
// surface.md "Bundle audit"):
//
//   - Each operand of an && is a term. So is each operand of the forms that
//     equal an &&: a negated ||, and a ternary with the constant false as a
//     branch.
//   - Each operand of an || is a side, taken apart as the whole is. So is
//     each of a negated && and of a ternary with the constant true as a
//     branch.
//   - Anything else is one term with all that it reads: a comparison, a
//     function call, a macro with its range and its predicate, and any other
//     ternary.
//
// A term that reads consumer.tags, consumer.tier or route is a residency
// term, and what else it reads is in Others. A term that reads none of the
// three only narrows. A side of an || without a residency term, beside one
// that has one, lets in whom that one keeps out, so what it reads is in
// Others too. A comparison of consumer with null, which guards every read of
// a Consumer, counts for neither.
//
// A source that does not check at the place is an error.
func (c *Compiler) Residency(src string) (expr.Residency, error) {
	se, _ := resolve(expr.Site{Place: expr.PlaceCandidateWhen})
	cc, iss := c.checked(se, src)
	if cc == nil {
		return expr.Residency{}, errors.New(firstMessage(iss))
	}
	w := &residencyWalker{
		a:       cc.ast.NativeRep(),
		objects: map[string]celtypes.Variable{},
		locals:  map[string]int{},
		others:  map[string]bool{},
	}
	for _, v := range celtypes.Variables(se.vars) {
		if v.Type.Kind() == types.StructKind {
			w.objects[v.Type.TypeName()] = v
		}
	}
	in := w.read(part{e: w.a.Expr()})
	return expr.Residency{Term: in.residency, Others: sortedKeys(w.others)}, nil
}

// residencyWalker reads the checked tree of one candidate's when.
type residencyWalker struct {
	a *ast.AST
	// objects holds the variable of each object type the place declares. It
	// declares one of each, so a field of a value of the type is a field of
	// that variable, whatever name the expression has for the value.
	objects map[string]celtypes.Variable
	// locals counts the variables of the macros in scope by name.
	locals map[string]int
	// others collects expr.Residency.Others.
	others map[string]bool
}

// inputs are what a part of an expression reads.
type inputs struct {
	// residency reports consumer.tags, consumer.tier or route.
	residency bool
	// others names everything else.
	others map[string]bool
}

// read returns what p reads, and adds to w.others what its residency terms
// read besides.
func (w *residencyWalker) read(p part) inputs {
	in := inputs{others: map[string]bool{}}
	how, parts := p.split()
	if how == oneTerm {
		w.collect(p.e, &in)
		if in.residency {
			maps.Copy(w.others, in.others)
		}
		return in
	}
	operands := make([]inputs, len(parts))
	for i, q := range parts {
		operands[i] = w.read(q)
		in.residency = in.residency || operands[i].residency
		maps.Copy(in.others, operands[i].others)
	}
	if how == anyOf && in.residency {
		for _, o := range operands {
			if !o.residency {
				maps.Copy(w.others, o.others)
			}
		}
	}
	return in
}

// part is an expression of a when, or with not its negation.
type part struct {
	e   ast.Expr
	not bool
}

// joint is how the parts of an expression make it up.
type joint uint8

const (
	// oneTerm is an expression that is not taken apart.
	oneTerm joint = iota
	// allOf is true when every part is, as an &&.
	allOf
	// anyOf is true when a part is, as an ||.
	anyOf
)

// split takes p apart, or reports that it is one term. A negated && is an ||
// of its negated operands, and a negated || an && of them.
func (p part) split() (joint, []part) {
	p = p.bare()
	if p.e.Kind() != ast.CallKind {
		return oneTerm, nil
	}
	call := p.e.AsCall()
	args := call.Args()
	fn := call.FunctionName()
	switch fn {
	case operators.LogicalAnd, operators.LogicalOr:
		parts := make([]part, len(args))
		for i, e := range args {
			parts[i] = part{e, p.not}
		}
		if (fn == operators.LogicalAnd) != p.not {
			return allOf, parts
		}
		return anyOf, parts
	case operators.Conditional:
		return p.branches(args[0], args[1], args[2])
	default:
		return oneTerm, nil
	}
}

// branches takes the ternary p apart, cond ? then : other, when a branch is
// a constant: with the branch false it equals an &&, and with the branch
// true an ||, of the condition or its negation and the other branch. A
// negation of p is one of each branch.
func (p part) branches(cond, then, other ast.Expr) (joint, []part) {
	yes, no := part{then, p.not}, part{other, p.not}
	yesValue, yesConst := yes.constant()
	noValue, noConst := no.constant()
	switch {
	case yesConst && !yesValue:
		return allOf, []part{{cond, true}, no}
	case noConst && !noValue:
		return allOf, []part{{cond, false}, yes}
	case yesConst:
		return anyOf, []part{{cond, false}, no}
	case noConst:
		return anyOf, []part{{cond, true}, yes}
	default:
		return oneTerm, nil
	}
}

// bare returns p without the negations around its expression.
func (p part) bare() part {
	for p.e.Kind() == ast.CallKind && p.e.AsCall().FunctionName() == operators.LogicalNot {
		p = part{p.e.AsCall().Args()[0], !p.not}
	}
	return p
}

// constant returns the value of p when its expression is true or false.
func (p part) constant() (value, ok bool) {
	p = p.bare()
	if p.e.Kind() != ast.LiteralKind {
		return false, false
	}
	b, ok := p.e.AsLiteral().(types.Bool)
	return bool(b) != p.not, ok
}

// collect adds what e reads to in.
func (w *residencyWalker) collect(e ast.Expr, in *inputs) {
	switch e.Kind() {
	case ast.IdentKind:
		w.whole(e.AsIdent(), in)
	case ast.SelectKind:
		w.selection(e.AsSelect(), in)
	case ast.CallKind:
		call := e.AsCall()
		if w.nullTest(call) {
			return
		}
		if call.IsMemberFunction() {
			w.collect(call.Target(), in)
		}
		for _, a := range call.Args() {
			w.collect(a, in)
		}
	case ast.ComprehensionKind:
		w.comprehension(e.AsComprehension(), in)
	case ast.ListKind:
		for _, el := range e.AsList().Elements() {
			w.collect(el, in)
		}
	case ast.MapKind:
		for _, ent := range e.AsMap().Entries() {
			w.collect(ent.AsMapEntry().Key(), in)
			w.collect(ent.AsMapEntry().Value(), in)
		}
	case ast.StructKind:
		for _, f := range e.AsStruct().Fields() {
			w.collect(f.AsStructField().Value(), in)
		}
	case ast.LiteralKind, ast.UnspecifiedExprKind:
	}
}

// variable returns the Ruralz variable that the identifier name is, which a
// variable of a macro of the same name hides.
func (w *residencyWalker) variable(name string) (expr.Var, bool) {
	if w.locals[name] > 0 {
		return 0, false
	}
	return varBit(name)
}

// whole adds the use of the variable name as a whole, of which every field
// counts as read.
func (w *residencyWalker) whole(name string, in *inputs) {
	bit, ok := w.variable(name)
	if !ok {
		return
	}
	in.residency = in.residency || bit == expr.VarRoute || bit == expr.VarConsumer
	if bit != expr.VarRoute {
		in.others[name] = true
	}
}

// selection adds x.f and has(x.f): of a variable the field, and of any other
// value what the value reads.
func (w *residencyWalker) selection(sel ast.SelectExpr, in *inputs) {
	op := sel.Operand()
	if t := w.a.GetType(op.ID()); t != nil {
		if v, ok := w.objects[t.TypeName()]; ok {
			f := sel.FieldName()
			if v.Bit == expr.VarRoute || (v.Bit == expr.VarConsumer && (f == "tags" || f == "tier")) {
				in.residency = true
			} else {
				in.others[v.Name+"."+f] = true
			}
			if op.Kind() == ast.IdentKind {
				return
			}
		}
	}
	w.collect(op, in)
}

// comprehension adds what a macro reads: its range, and its predicate, which
// has variables of its own.
func (w *residencyWalker) comprehension(c ast.ComprehensionExpr, in *inputs) {
	w.collect(c.IterRange(), in)
	w.collect(c.AccuInit(), in)
	iter := []string{c.IterVar()}
	if c.HasIterVar2() {
		iter = append(iter, c.IterVar2())
	}
	w.locals[c.AccuVar()]++
	for _, n := range iter {
		w.locals[n]++
	}
	w.collect(c.LoopCondition(), in)
	w.collect(c.LoopStep(), in)
	// The result sees the accumulator only.
	for _, n := range iter {
		w.locals[n]--
	}
	w.collect(c.Result(), in)
	w.locals[c.AccuVar()]--
}

// nullTest reports a comparison of consumer itself with null.
func (w *residencyWalker) nullTest(call ast.CallExpr) bool {
	args := call.Args()
	if fn := call.FunctionName(); (fn != operators.Equals && fn != operators.NotEquals) || len(args) != 2 {
		return false
	}
	return (w.isConsumer(args[0]) && isNull(args[1])) || (isNull(args[0]) && w.isConsumer(args[1]))
}

// isConsumer reports whether e is the variable consumer.
func (w *residencyWalker) isConsumer(e ast.Expr) bool {
	if e.Kind() != ast.IdentKind {
		return false
	}
	bit, ok := w.variable(e.AsIdent())
	return ok && bit == expr.VarConsumer
}

// isNull reports the literal null.
func isNull(e ast.Expr) bool {
	if e.Kind() != ast.LiteralKind {
		return false
	}
	_, ok := e.AsLiteral().(types.Null)
	return ok
}
