// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"maps"
	"slices"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown"

	"github.com/ravindu-rev/ruralz/internal/filter/authz/opa/check"
)

// own is a function that takes the place of one of OPA's. It returns what OPA's does and
// counts as it goes (budget). Where it returns nil, OPA's own one answers: for an operand
// of a wrong type, whose error it has, and where the cost of the built-in is all there is
// to count.
type own func(b *budget, ops []*ast.Term) *ast.Term

// cost counts what a call of OPA's own function takes at most, before it runs.
type cost func(b *budget, ops []*ast.Term)

// callSteps is what a call takes beside its work.
const callSteps = 5

// owns returns the functions of this package, by the names of the built-ins.
func owns() map[string]own {
	out := map[string]own{}
	for _, m := range []map[string]own{
		comparisons(), builders(), decoders(), finders(), globs(), graphs(), regexes(), {"net.cidr_contains_matches": matchNetworks, "strings.render_template": render},
	} {
		maps.Copy(out, m)
	}
	return out
}

// costs returns what counts the work of the other built-ins, by their names.
func costs() map[string]cost {
	out := map[string]cost{}
	for _, m := range []map[string]cost{collections(), encodings(), graphqls(), networks(), numbers(), texts(), tokens(), {"json.patch": patch, "regex.is_valid": validRegex}} {
		maps.Copy(out, m)
	}
	return out
}

// calculated returns the built-ins of OPA whose result can hold a number that is longer
// than those of the operands, or that stands in a text.
func calculated() []string {
	return []string{
		"bits.lsh", "crypto.x509.parse_certificate_request", "crypto.x509.parse_certificates", "io.jwt.decode", "minus",
		"mul", "plus", "product", "rego.parse_module", "sum", "to_number", "units.parse", "units.parse_bytes",
	}
}

// functions returns the functions that an evaluation runs for the Counted built-ins, by the
// names under which a Program calls them.
func functions() map[string]*topdown.Builtin {
	owns, costs, calculated := owns(), costs(), calculated()
	out := map[string]*topdown.Builtin{}
	for name, decl := range check.Counted() {
		opas := topdown.GetBuiltin(name)
		if slices.Contains(calculated, name) {
			opas = limited(opas)
		}
		out[decl.Name] = &topdown.Builtin{Decl: decl, Func: counted(decl.Decl.Arity(), opas, owns[name], costs[name])}
	}
	out[check.Counted()["walk"].Name].Func = walk // It alone has more than one result.
	return out
}

// limited returns the function of a built-in whose result may only have numbers that a
// request may have too (budget.digits).
func limited(opas topdown.BuiltinFunc) topdown.BuiltinFunc {
	return func(bctx topdown.BuiltinContext, ops []*ast.Term, iter func(*ast.Term) error) error {
		b := bctx.Cancel.(*budget)
		return opas(bctx, ops, func(t *ast.Term) error {
			if b.digits(t.Value); b.err() != nil {
				return topdown.Halt{Err: b.err()}
			}
			return iter(t)
		})
	}
}

// counted returns the function of a built-in that counts its work toward the budget of the
// evaluation, and ends this one where there is not enough left. The built-in has arity
// operands. OPA hands over one more, the variable for the result, where the Rego uses that.
// opas is OPA's function.
func counted(arity int, opas topdown.BuiltinFunc, own own, cost cost) topdown.BuiltinFunc {
	return func(bctx topdown.BuiltinContext, ops []*ast.Term, iter func(*ast.Term) error) error {
		b := bctx.Cancel.(*budget)
		b.spend(callSteps)
		var out *ast.Term
		if own != nil {
			out = own(b, ops[:arity])
		}
		if out == nil && cost != nil {
			cost(b, ops[:arity])
		}
		if err := b.err(); err != nil {
			return topdown.Halt{Err: err}
		}
		if out != nil {
			return iter(out)
		}
		return opas(bctx, ops, iter)
	}
}
