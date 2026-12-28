// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the ai.token-budget Policy type
// (docs/architecture/06-ai-llm-gateway.md "Shared and currency budgets";
// docs/architecture/02-configuration-model.md "Registered from feature
// documents"): the rules of config.limits[] that the schema cannot state,
// which stage H runs in every binary through
// internal/filter/builtin/checks.Table(), and which Problem gives the
// Filter's Build. The schema holds the fields each entry takes, the least
// tokens and the form of a currency; the quota that config.consumerQuota
// names is a rule of stage H (RZ-CFG-009), and the prices a currency needs
// one of stage K (RZ-CFG-056). It lives apart from the Filter, which reaches
// the State Store, so checks.Table() links it alone into every binary
// (docs/engineering/02-repository-layout-and-conventions.md "Package
// layers").
package check

import (
	"errors"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is RZ-CFG-005, the code of every rule: a config the Filter
// cannot use.
const CodeConfig = "RZ-CFG-005"

// MaxLimits is how many limits[] entries one Policy holds (target).
const MaxLimits = 8

// finding is one rule a config breaks, at a path under spec.config.
type finding struct {
	path          diag.Path
	message, hint string
}

// budget is what a limits[] entry counts and for how long: two entries of
// one budget would share a counter, whose key holds the unit and the
// window.
type budget struct {
	// unit is "tokens" or the currency of an amount.
	unit string
	// window is the window's length, 0 with calendar.
	window   time.Duration
	calendar v1alpha1.QuotaCalendar
}

// period says how long the budget lasts, for a message.
func (b budget) period() string {
	if b.calendar != "" {
		return "calendar " + string(b.calendar)
	}
	return b.window.String()
}

// findings returns the rules cfg breaks, in config order: more than
// MaxLimits entries; per entry an amount no budget can count
// (internal/ai/price), a window below 1s or not in whole seconds, and the
// unit, or currency, and window of an earlier entry.
func findings(cfg *v1alpha1.AITokenBudgetConfig) []finding {
	var out []finding
	at := func(i int, elems ...diag.PathElem) diag.Path {
		return append(diag.Path{diag.Field("limits"), diag.Index(i)}, elems...)
	}
	if len(cfg.Limits) > MaxLimits {
		out = append(out, finding{
			at(MaxLimits), "more than " + strconv.Itoa(MaxLimits) + " limits",
			"keep at most " + strconv.Itoa(MaxLimits) + " limits per Policy",
		})
	}
	first := map[budget]int{}
	for i, l := range cfg.Limits {
		b := budget{unit: "tokens", calendar: l.Calendar}
		if l.Tokens == nil {
			b.unit = l.Currency
		}
		if l.Amount != nil {
			if _, err := price.Amount(*l.Amount); err != nil {
				out = append(out, finding{
					at(i, diag.Field("amount")), "amount " + diag.Quote(string(*l.Amount)) + " is not a budget: " + err.Error(),
					"write a decimal above zero with at most six decimals",
				})
			}
		}
		if l.Window != nil {
			b.window = time.Duration(*l.Window)
			if b.window < time.Second || b.window%time.Second != 0 {
				out = append(out, finding{
					at(i, diag.Field("window")), "window " + b.window.String() + " is not at least 1s in whole seconds",
					"use a whole number of seconds, or calendar: month",
				})
			}
		}
		if j, dup := first[b]; dup {
			out = append(out, finding{
				at(i), "limits " + strconv.Itoa(j) + " and " + strconv.Itoa(i) + " both budget " + b.unit + " per " + b.period(),
				"two such limits would share one counter: keep the lower one",
			})
			continue
		}
		first[b] = i
	}
	return out
}

// Problem returns the first rule cfg breaks as the RZ-CFG-005 that the
// Filter's Factory refuses it with; nil for a config Check accepts.
func Problem(cfg *v1alpha1.AITokenBudgetConfig) error {
	fs := findings(cfg)
	if len(fs) == 0 {
		return nil
	}
	return errcode.Wrap(CodeConfig, errors.New("config."+fs[0].path.String()+": "+fs[0].message))
}

var _ hub.PolicyCheck = Check

// Check is the offline check of an ai.token-budget Policy (a
// hub.PolicyCheck run at stage H by every binary): each rule findings lists
// is one RZ-CFG-005 error at its path under spec.config. A resource whose
// Config is not a decoded AITokenBudgetConfig yields nothing.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.AITokenBudgetConfig)
	if !ok || cfg == nil {
		return
	}
	for _, f := range findings(cfg) {
		p := append(diag.Path{diag.Field("spec"), diag.Field("config")}, f.path...)
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{
			Code: CodeConfig, Severity: diag.SeverityError, Location: l,
			Resource: r.ResourceID(), Path: p, Message: f.message, Hint: f.hint,
		})
	}
}
