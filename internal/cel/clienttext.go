// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"errors"
	"slices"

	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/overloads"
	"cel.dev/cel-go/common/types"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// clientVars are the variables whose values a client can choose: its
// request, and the Consumer and the claims that its credential names.
const clientVars = expr.VarRequest | expr.VarConsumer | expr.VarAuth

// ClientText reports whether src, the body of a transform.request, writes
// text of a client as it is (docs/reference/01-cli-and-api-surface.md
// "Bundle audit"). It reads the checked tree:
//
//   - The result is text when it is a string or bytes, or when a branch of
//     the ternary that yields it is. Any other result is written as JSON,
//     which escapes the text in it.
//   - The text is a client's when a value of request, consumer or auth is in
//     it. A condition only chooses between texts, and a number, a boolean or
//     a time holds none.
//
// A result whose type is known only at runtime, such as request.body.prompt,
// is all the client's, with no text of the operator around it, and counts as
// none.
//
// A source that does not check at the place is an error.
func (c *Compiler) ClientText(src string) (bool, error) {
	se, _ := resolve(expr.Site{Place: expr.PlaceTransformRequestBody, Scope: phase.ScopeUpstream})
	cc, iss := c.checked(se, src)
	if cc == nil {
		return false, errors.New(firstMessage(iss))
	}
	w := &clientTextWalker{a: cc.ast.NativeRep(), locals: map[string]int{}}
	return w.written(w.a.Expr()), nil
}

// clientTextWalker follows the text of a client through a checked tree.
type clientTextWalker struct {
	a *ast.AST
	// locals counts the variables of the macros in scope by name.
	locals map[string]int
}

// written reports whether the result e, or a branch of it, is text with text
// of a client in it.
func (w *clientTextWalker) written(e ast.Expr) bool {
	if e.Kind() == ast.CallKind {
		args := e.AsCall().Args()
		switch e.AsCall().FunctionName() {
		case operators.Conditional:
			return w.written(args[1]) || w.written(args[2])
		case overloads.TypeConvertDyn:
			return w.written(args[0])
		}
	}
	switch w.a.GetType(e.ID()).Kind() {
	case types.StringKind, types.BytesKind:
		return w.holds(e)
	default:
		return false
	}
}

// holds reports whether text of a client may be in the value of e.
func (w *clientTextWalker) holds(e ast.Expr) bool {
	switch w.a.GetType(e.ID()).Kind() {
	case types.BoolKind, types.IntKind, types.UintKind, types.DoubleKind, types.DurationKind, types.TimestampKind:
		return false
	default:
	}
	switch e.Kind() {
	case ast.IdentKind:
		bit, ok := varBit(e.AsIdent())
		return ok && bit&clientVars != 0 && w.locals[e.AsIdent()] == 0
	case ast.SelectKind:
		return w.holds(e.AsSelect().Operand())
	case ast.CallKind:
		call := e.AsCall()
		return (call.IsMemberFunction() && w.holds(call.Target())) || slices.ContainsFunc(call.Args(), w.holds)
	case ast.ComprehensionKind:
		return w.comprehension(e.AsComprehension())
	case ast.ListKind:
		return slices.ContainsFunc(e.AsList().Elements(), w.holds)
	case ast.MapKind:
		return slices.ContainsFunc(e.AsMap().Entries(), func(ent ast.EntryExpr) bool {
			return w.holds(ent.AsMapEntry().Key()) || w.holds(ent.AsMapEntry().Value())
		})
	case ast.StructKind:
		return slices.ContainsFunc(e.AsStruct().Fields(), func(f ast.EntryExpr) bool { return w.holds(f.AsStructField().Value()) })
	default:
		return false
	}
}

// comprehension is holds for a macro: its variables hold what its range
// does, whatever name they have.
func (w *clientTextWalker) comprehension(c ast.ComprehensionExpr) bool {
	if w.holds(c.IterRange()) || w.holds(c.AccuInit()) {
		return true
	}
	locals := []string{c.AccuVar(), c.IterVar()}
	if c.HasIterVar2() {
		locals = append(locals, c.IterVar2())
	}
	for _, n := range locals {
		w.locals[n]++
	}
	held := w.holds(c.LoopStep())
	// The result sees the accumulator only.
	for _, n := range locals[1:] {
		w.locals[n]--
	}
	held = held || w.holds(c.Result())
	w.locals[c.AccuVar()]--
	return held
}
