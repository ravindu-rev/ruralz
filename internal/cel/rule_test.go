// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
)

// TestRuleDecide covers the outcomes of an x-ruralz-validations rule: true
// holds, false and a runtime failure fail, and an outcome that depends on
// an expr.Unknown waits, however the rule reaches it: a selection, a
// comprehension variable or a failure on a value holding one; a logical
// operator that decides without the unknown still decides.
func TestRuleDecide(t *testing.T) {
	c := newCompiler(t)
	unknown := expr.Unknown{}
	tests := []struct {
		name, src string
		self      any
		want      expr.RuleOutcome
		wantErr   bool
	}{
		{name: "holds", src: "self.n < 10", self: map[string]any{"n": json.Number("3")}, want: expr.RuleHolds},
		{name: "fails", src: "self.n < 10", self: map[string]any{"n": json.Number("30")}, want: expr.RuleFails},
		{name: "a double", src: "self.ratio <= 0.5", self: map[string]any{"ratio": json.Number("0.25")}, want: expr.RuleHolds},
		{
			name: "a list size", src: "self.denyCountries.size() <= 2",
			self: map[string]any{"denyCountries": []any{"AQ", "BV", "CC"}}, want: expr.RuleFails,
		},
		{name: "a scalar self", src: "self.size() >= 4", self: "abc", want: expr.RuleFails},
		{name: "an unknown member waits", src: "self.apiKey.size() >= 32", self: map[string]any{"apiKey": unknown}, want: expr.RuleWaits},
		{name: "an unknown self waits", src: "self.size() >= 32", self: unknown, want: expr.RuleWaits},
		{
			name: "or decides without the unknown", src: "self.mode == 'open' || self.apiKey.size() >= 32",
			self: map[string]any{"mode": "open", "apiKey": unknown}, want: expr.RuleHolds,
		},
		{
			name: "and decides without the unknown", src: "self.mode == 'open' && self.apiKey.size() >= 32",
			self: map[string]any{"mode": "closed", "apiKey": unknown}, want: expr.RuleFails,
		},
		{
			name: "an unknown through a comprehension waits", src: "self.items.all(i, i.secret.size() > 3)",
			self: map[string]any{"items": []any{map[string]any{"secret": unknown}}}, want: expr.RuleWaits,
		},
		{name: "presence of an unknown member waits", src: "has(self.apiKey)", self: map[string]any{"apiKey": unknown}, want: expr.RuleWaits},
		{name: "a runtime failure fails", src: "self.missing > 1", self: map[string]any{}, want: expr.RuleFails, wantErr: true},
		{
			name: "a runtime failure beside an unknown waits", src: "self.missing > 1",
			self: map[string]any{"apiKey": unknown}, want: expr.RuleWaits,
		},
		{name: "a non-bool dyn result fails", src: "self.flag", self: map[string]any{"flag": "yes"}, want: expr.RuleFails, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, iss := c.CompileRule(tt.src)
			if r == nil {
				t.Fatalf("CompileRule(%q) = %v", tt.src, iss)
			}
			if r.Source() != tt.src {
				t.Errorf("Source() = %q", r.Source())
			}
			got, err := r.Decide(tt.self)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("Decide(%v) = %v, %v; want %v, error %v", tt.self, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// TestCompileRuleIssues: a rule that does not parse, type-check or yield
// bool, or reads a variable other than self, is RZ-CFG-014; one whose
// estimate at nominal sizes passes the ceiling is RZ-CFG-015.
func TestCompileRuleIssues(t *testing.T) {
	c := newCompiler(t)
	for src, code := range map[string]string{
		"self.":               codeInvalid,
		"":                    codeInvalid,
		"1 + 1":               codeInvalid,
		"request.path == '/'": codeInvalid,
		"self.a.all(x, self.b.all(y, self.c.all(z, x == y && y == z)))": codeCost,
	} {
		r, iss := c.CompileRule(src)
		if r != nil || len(iss) == 0 {
			t.Errorf("CompileRule(%q) = %v, %v; want findings", src, r, iss)
			continue
		}
		if iss[0].Code != code {
			t.Errorf("CompileRule(%q) code = %s (%s), want %s", src, iss[0].Code, iss[0].Message, code)
		}
	}
}

// TestRuleCostLimit: every rule runs under the runtime cost limit, since a
// config's lists have no cap, so a rule that passes it on a large value
// fails with KindCostLimit.
func TestRuleCostLimit(t *testing.T) {
	c := newCompiler(t)
	r, iss := c.CompileRule("self.l.all(x, x != -1)")
	if r == nil {
		t.Fatal(iss)
	}
	l := make([]any, 1_000_000)
	for i := range l {
		l[i] = json.Number("1")
	}
	got, err := r.Decide(map[string]any{"l": l})
	var ee *expr.EvalError
	if got != expr.RuleFails || !errors.As(err, &ee) || ee.Kind != expr.KindCostLimit {
		t.Errorf("Decide = %v, %v; want RuleFails with the cost limit", got, err)
	}
}
