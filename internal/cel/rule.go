// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	celgo "cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/interpreter"

	"github.com/ravindu-rev/ruralz/internal/cel/celtypes"
	"github.com/ravindu-rev/ruralz/internal/expr"
)

// rule is the expr.Rule of a compiled x-ruralz-validations rule. It is
// immutable and safe for concurrent evaluation.
type rule struct {
	src string
	prg celgo.Program
}

// Compile-time check of the contract.
var _ expr.Rule = (*rule)(nil)

// CompileRule compiles src at expr.PlaceValidationRule: bool over self, a
// dyn JSON value, cost-checked at nominal sizes like every place
// (RZ-CFG-014, RZ-CFG-015). The program always runs under the runtime
// cost limit, since self has no size cap
// (docs/architecture/02-configuration-model.md "Limits").
func (c *Compiler) CompileRule(src string) (expr.Rule, []expr.Issue) {
	cc, iss := c.compile(expr.Site{Place: expr.PlaceValidationRule}, src)
	if cc == nil {
		return nil, iss
	}
	prg, err := cc.env.Program(cc.ast, celgo.EvalOptions(celgo.OptOptimize), celgo.CostLimit(runtimeCostLimit))
	if err != nil {
		return nil, []expr.Issue{wholeIssue(codeInvalid, cc.se, "plan: "+err.Error(), "")}
	}
	return &rule{src: src, prg: prg}, nil
}

// Source returns the rule's text.
func (r *rule) Source() string { return r.src }

// Decide evaluates the rule with self bound to v. An expr.Unknown in v is
// CEL's unknown, which every operation reading it propagates: a result
// that depends on one, and a runtime failure on a value holding one, wait
// for whoever sees the value. A runtime failure on a value without one
// refuses it, as the place's runtime-error rule says.
func (r *rule) Decide(v any) (expr.RuleOutcome, error) {
	act, err := interpreter.NewActivation(map[string]any{"self": celtypes.FromNative(v).Val()})
	if err != nil {
		return expr.RuleFails, expr.NewEvalError(expr.PlaceValidationRule, expr.KindOther, err.Error())
	}
	out, _, err := r.prg.Eval(act)
	unknown := holdsUnknown(v)
	switch {
	case err != nil:
		if unknown {
			return expr.RuleWaits, nil
		}
		return expr.RuleFails, expr.NewEvalError(expr.PlaceValidationRule, errorKind(err), err.Error())
	case types.IsUnknown(out):
		return expr.RuleWaits, nil
	}
	b, ok := out.(types.Bool)
	switch {
	case !ok && unknown:
		return expr.RuleWaits, nil
	case !ok:
		return expr.RuleFails, expr.NewEvalError(expr.PlaceValidationRule, expr.KindResultType,
			"result has type "+out.Type().TypeName()+", want bool")
	case bool(b):
		return expr.RuleHolds, nil
	default:
		return expr.RuleFails, nil
	}
}

// holdsUnknown reports whether the JSON tree v holds an expr.Unknown.
func holdsUnknown(v any) bool {
	switch x := v.(type) {
	case expr.Unknown:
		return true
	case map[string]any:
		for _, e := range x {
			if holdsUnknown(e) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if holdsUnknown(e) {
				return true
			}
		}
	}
	return false
}
