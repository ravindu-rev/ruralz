// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tokens is a limit of n tokens per window.
func tokens(n int64, window time.Duration) v1alpha1.TokenBudgetLimit {
	w := v1alpha1.Duration(window)
	return v1alpha1.TokenBudgetLimit{Tokens: &n, Window: &w}
}

// amount is a limit of a currency per window.
func amount(d v1alpha1.Decimal, currency string, window time.Duration) v1alpha1.TokenBudgetLimit {
	w := v1alpha1.Duration(window)
	return v1alpha1.TokenBudgetLimit{Amount: &d, Currency: currency, Window: &w}
}

// monthly is limit counted per calendar month instead of its window.
func monthly(l v1alpha1.TokenBudgetLimit) v1alpha1.TokenBudgetLimit {
	l.Window, l.Calendar = nil, v1alpha1.QuotaCalendarMonth
	return l
}

// check returns what Check reports on cfg, as "<path>: <message>".
func check(t *testing.T, cfg any) []string {
	t.Helper()
	r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "budget"}, Config: cfg}
	var out []string
	Check(r, func(p diag.Path) diag.Location { return diag.Location{File: p.String()} }, func(d diag.Diagnostic) {
		if d.Code != CodeConfig || d.Severity != diag.SeverityError || d.File != d.Path.String() || d.Resource == nil || d.Resource.Name != "budget" {
			t.Errorf("Check reported %+v, want an %s error at its own path", d, CodeConfig)
		}
		out = append(out, strings.TrimPrefix(d.Path.String(), "spec.config.")+": "+d.Message)
	})
	return out
}

// TestCheck: every rule of limits[] the schema cannot state is reported at
// its own field: the most entries, an amount no budget counts, a window
// that is not whole seconds, and two entries that would share one counter.
// Entries apart in unit, currency or window are different budgets, a
// calendar month and a window of its length too.
func TestCheck(t *testing.T) {
	many := func(n int) []v1alpha1.TokenBudgetLimit {
		var out []v1alpha1.TokenBudgetLimit
		for i := range n {
			out = append(out, tokens(1, time.Duration(i+1)*time.Second))
		}
		return out
	}
	tests := []struct {
		name   string
		limits []v1alpha1.TokenBudgetLimit
		want   []string
	}{
		{"consumerQuota alone", nil, nil},
		{"tokens and amounts", []v1alpha1.TokenBudgetLimit{
			tokens(100_000, time.Minute), tokens(100_000, time.Hour), monthly(tokens(5_000_000, 0)),
			amount("0.000001", "USD", time.Minute), amount("9007199254.740991", "EUR", time.Minute), monthly(amount("250.00", "USD", 0)),
			tokens(1, 720*time.Hour), tokens(1, 744*time.Hour),
		}, nil},
		{"eight limits", many(MaxLimits), nil},
		{"nine limits", many(MaxLimits + 1), []string{"limits[8]: more than 8 limits"}},
		{"ten limits are one finding", many(MaxLimits + 2), []string{"limits[8]: more than 8 limits"}},
		{"amount of zero", []v1alpha1.TokenBudgetLimit{amount("0.00", "USD", time.Hour)}, []string{
			`limits[0].amount: amount "0.00" is not a budget: it is not above zero`,
		}},
		{"amount with seven decimals", []v1alpha1.TokenBudgetLimit{amount("1.0000001", "USD", time.Hour)}, []string{
			`limits[0].amount: amount "1.0000001" is not a budget: it has more than 6 decimals`,
		}},
		{"amount above the most millionths", []v1alpha1.TokenBudgetLimit{amount("9007199254.740992", "USD", time.Hour)}, []string{
			`limits[0].amount: amount "9007199254.740992" is not a budget: it is above 9007199254.740991, the most a budget counts`,
		}},
		{"amount that is no decimal", []v1alpha1.TokenBudgetLimit{amount("-1", "USD", time.Hour)}, []string{
			`limits[0].amount: amount "-1" is not a budget: it is not a decimal number`,
		}},
		{"window below a second", []v1alpha1.TokenBudgetLimit{tokens(1, 999*time.Millisecond)}, []string{
			"limits[0].window: window 999ms is not at least 1s in whole seconds",
		}},
		{"window of zero", []v1alpha1.TokenBudgetLimit{tokens(1, 0)}, []string{
			"limits[0].window: window 0s is not at least 1s in whole seconds",
		}},
		{"window of a broken second", []v1alpha1.TokenBudgetLimit{tokens(1, 1500*time.Millisecond)}, []string{
			"limits[0].window: window 1.5s is not at least 1s in whole seconds",
		}},
		{"two of tokens per window", []v1alpha1.TokenBudgetLimit{
			tokens(5, time.Minute), amount("1", "USD", time.Minute), tokens(9, 60*time.Second),
		}, []string{"limits[2]: limits 0 and 2 both budget tokens per 1m0s"}},
		{"two of one currency per month", []v1alpha1.TokenBudgetLimit{
			monthly(amount("1", "USD", 0)), monthly(amount("1", "EUR", 0)), monthly(amount("2", "USD", 0)),
		}, []string{"limits[2]: limits 0 and 2 both budget USD per calendar month"}},
		{"three alike name the first", []v1alpha1.TokenBudgetLimit{
			tokens(1, time.Hour), tokens(2, time.Hour), tokens(3, time.Hour),
		}, []string{
			"limits[1]: limits 0 and 1 both budget tokens per 1h0m0s",
			"limits[2]: limits 0 and 2 both budget tokens per 1h0m0s",
		}},
		{"every finding of an entry", []v1alpha1.TokenBudgetLimit{amount("x", "USD", time.Millisecond)}, []string{
			`limits[0].amount: amount "x" is not a budget: it is not a decimal number`,
			"limits[0].window: window 1ms is not at least 1s in whole seconds",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &v1alpha1.AITokenBudgetConfig{Limits: tt.limits}
			if got := check(t, cfg); !slices.Equal(got, tt.want) {
				t.Errorf("Check =\n %s\nwant\n %s", strings.Join(got, "\n "), strings.Join(tt.want, "\n "))
			}
			err := Problem(cfg)
			if len(tt.want) == 0 {
				if err != nil {
					t.Errorf("Problem = %v, want nil as Check accepts the config", err)
				}
				return
			}
			if code, _ := errcode.CodeOf(err); code != CodeConfig || !strings.Contains(err.Error(), "config."+tt.want[0]) {
				t.Errorf("Problem = %v, want an %s error with the first finding", err, CodeConfig)
			}
		})
	}
}

// TestCheckIgnoresOthers: a resource without a decoded ai.token-budget
// config yields nothing, and neither does a call with nothing to report to.
func TestCheckIgnoresOthers(t *testing.T) {
	for name, cfg := range map[string]any{
		"none": nil, "nil config": (*v1alpha1.AITokenBudgetConfig)(nil), "another type": &v1alpha1.RateLimitConfig{},
	} {
		if got := check(t, cfg); got != nil {
			t.Errorf("%s: Check = %v, want nothing", name, got)
		}
	}
	Check(nil, nil, func(d diag.Diagnostic) { t.Errorf("Check(nil) reported %v", d) })
	Check(&hub.Resource{Config: &v1alpha1.AITokenBudgetConfig{Limits: []v1alpha1.TokenBudgetLimit{tokens(1, 0)}}}, nil, nil)
}
