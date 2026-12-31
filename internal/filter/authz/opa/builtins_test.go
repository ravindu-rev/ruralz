// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown"

	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
)

// answer is what a call of a built-in gives.
type answer struct {
	results []string
	err     error
}

// errPanic stands for a panic in a built-in, which the pipeline makes a decision that cannot
// be made.
var errPanic = errors.New("panic")

// call runs a built-in with operands and the budget b.
func call(f topdown.BuiltinFunc, b *budget, ops []*ast.Term) (a answer) {
	defer func() {
		if recover() != nil {
			a.err = errPanic
		}
	}()
	a.err = f(topdown.BuiltinContext{Cancel: b}, ops, func(t *ast.Term) error {
		a.results = append(a.results, t.String())
		return nil
	})
	return a
}

// TestBuiltinsAnswerLikeOPA calls each built-in whose work a Node counts with operands made
// at random, and compares what it gives with what OPA's own function does.
func TestBuiltinsAnswerLikeOPA(t *testing.T) {
	const calls = 400
	ps := newPatterns()
	functions, specials := functions(), specials()
	maps.Copy(specials, tokenSamples(t))
	for name, decl := range check.Counted() {
		t.Run(name, func(t *testing.T) {
			f, opas, s := functions[decl.Name].Func, topdown.GetBuiltin(name), newSampler(name)
			answered := 0
			for range calls {
				ops := s.operands(decl.Decl, specials[name])
				if !decl.Relation && s.IntN(2) == 0 {
					// Where the Rego uses the result, OPA hands over what it becomes as well.
					ops = append(ops, of(s, ast.VarTerm("result"), s.value(1)))
				}
				before := arr(ops...).String()
				got := call(f, newBudget(ps), ops)
				if after := arr(ops...).String(); after != before {
					t.Fatalf("%s changed its operands %s to %s", name, before, after)
				}
				if halted(got.err) != nil {
					continue // More than a request may ask for, such as a range of many numbers.
				}
				want := call(opas, newBudget(ps), ops)
				if !slices.Equal(got.results, want.results) || (got.err == nil) != (want.err == nil) {
					t.Fatalf("%s(%s) = %v and %v, want %v and %v", name, before, got.results, got.err, want.results, want.err)
				}
				if got.err != nil && message(got.err) != message(want.err) && !errors.Is(got.err, errPanic) && !errors.Is(want.err, errPanic) {
					t.Fatalf("%s(%s): %v, want %v", name, before, got.err, want.err)
				}
				if want.err == nil {
					answered++
				}
			}
			if answered < calls/5 {
				t.Errorf("%s answered %d of %d calls, want more", name, answered, calls)
			}
		})
	}
}

// message returns what is the same in each text of an error: one about ASN.1 has an address
// in it, and one about GraphQL has names in any order.
func message(err error) string {
	return regexp.MustCompile("tag:0x[0-9a-f]+|Did you mean .*").ReplaceAllString(err.Error(), "")
}

// TestEachBuiltinCounts checks that each built-in whose work grows with its operands has
// a function or a cost of its own, and that no name of these is a wrong one.
func TestEachBuiltinCounts(t *testing.T) {
	counted := check.Counted()
	own, cost := owns(), costs()
	for name := range counted {
		if own[name] == nil && cost[name] == nil && name != "walk" {
			t.Errorf("%s counts nothing", name)
		}
	}
	for _, name := range slices.Concat(slices.Collect(maps.Keys(own)), slices.Collect(maps.Keys(cost)), calculated()) {
		if counted[name] == nil {
			t.Errorf("%s is no built-in whose work is counted", name)
		}
	}
}

// halted returns the error with which a call ended the evaluation, or nil.
func halted(err error) error {
	if h, ok := errors.AsType[topdown.Halt](err); ok {
		return h.Err
	}
	return nil
}
