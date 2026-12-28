// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeOutputCap is RZ-CFG-034: an AIModel reachable from a Route with an
// ai.token-budget Policy sets no limits.maxOutputTokens.
const CodeOutputCap = "RZ-CFG-034"

// chainRules is stage K: the effective-chain rules of b, whose effective
// Filter Chains are chains (docs/architecture/02-configuration-model.md,
// Figure 3). Both are about the AIModels that a Route whose chain holds an
// ai.token-budget Policy reaches: the output cap a Token Budget reserves
// (outputCaps) and the price it charges (budgetPrices).
func chainRules(b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable) diag.List {
	return append(outputCaps(b, chains, files), budgetPrices(b, chains, files)...)
}

// outputCaps returns the RZ-CFG-034 findings, from the configuration
// model's Policy section: each AIModel without limits.maxOutputTokens that
// a Route whose effective chain holds an ai.token-budget Policy reaches is
// reported once, at its limits or, without them, at the resource, with
// every such Route as a related location in canonical order. A Token Budget
// reserves the input estimate plus the output cap, which is
// limits.maxOutputTokens when a client sends none (foundation pack section
// 8.9).
func outputCaps(b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable) diag.List {
	type reached struct {
		model  *hub.Resource
		routes []*hub.Resource
	}
	var order []string
	byModel := map[string]*reached{}
	for _, r := range b.Resources() {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil || !holdsTokenBudget(chains[r.Name]) {
			continue
		}
		for _, mr := range reachedModels(b, rt) {
			m, _ := hub.Object[v1alpha1.AIModel](mr)
			if m.Spec.Limits != nil && m.Spec.Limits.MaxOutputTokens != nil {
				continue
			}
			x := byModel[mr.Name]
			if x == nil {
				x = &reached{model: mr}
				byModel[mr.Name] = x
				order = append(order, mr.Name)
			}
			x.routes = append(x.routes, r)
		}
	}
	// AIModels of one kind sort canonically by name; b lists the Routes in
	// that order, so each model's Routes are too.
	slices.Sort(order)
	var ds diag.List
	for _, name := range order {
		x := byModel[name]
		limits := diag.Path{diag.Field("spec"), diag.Field("limits")}
		loc := x.model.Source.Start
		if n, ok := x.model.Tree.At(limits); ok && n.Style != tree.StyleDefaulted && n.Pos.Known() {
			loc = locate(files, x.model, n.Pos)
		}
		related := make([]diag.Related, len(x.routes))
		for i, r := range x.routes {
			related[i] = reachedFrom(r)
		}
		ds = append(ds, diag.Diagnostic{
			Code: CodeOutputCap, Severity: diag.SeverityError, Location: loc, Resource: x.model.ResourceID(),
			Path:    limits.Append(diag.Field("maxOutputTokens")),
			Message: "AIModel " + strconv.Quote(name) + " sets no limits.maxOutputTokens, but a Route with an ai.token-budget Policy reaches it",
			Hint:    "set limits.maxOutputTokens: a Token Budget reserves it as the output cap when a client sends none",
			Related: related,
		})
	}
	return ds
}

// reachedFrom is the related location of the Route r of a finding about
// what it reaches.
func reachedFrom(r *hub.Resource) diag.Related {
	return diag.Related{Location: r.Source.Start, Message: "reached from Route " + strconv.Quote(r.Name) + " in"}
}

// currencyBudget is an amount in one currency that an ai.token-budget
// Policy budgets, with the place that sets the currency.
type currencyBudget struct {
	currency string
	loc      diag.Location
}

// budgetPrices returns the RZ-CFG-056 findings of stage K. A Token Budget
// in currency charges the cost of an attempt and no currency is converted,
// so every candidate of every AIModel that a Route with such a budget
// reaches needs a price in its currency
// (docs/architecture/06-ai-llm-gateway.md "Shared and currency budgets").
// Each candidate and currency is one finding, at the candidate, with the
// first such budget in the chain of the first such Route in canonical
// order, that Route and the AIProvider as related locations. A candidate
// whose AIProvider does not resolve has a finding at stage H.
func budgetPrices(b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable) diag.List {
	type use struct{ model, currency string }
	seen := map[use]bool{}
	budgets := tokenBudgets{b: b, files: files, byPolicy: map[string][]currencyBudget{}}
	var ds diag.List
	for _, r := range b.Resources() {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil || !holdsTokenBudget(chains[r.Name]) {
			continue
		}
		spent := budgets.of(chains[r.Name])
		if len(spent) == 0 {
			continue
		}
		for _, mr := range reachedModels(b, rt) {
			for _, bd := range spent {
				if u := (use{model: mr.Name, currency: bd.currency}); !seen[u] {
					seen[u] = true
					ds = append(ds, unpricedCandidates(b, mr, bd, r, files)...)
				}
			}
		}
	}
	return ds
}

// unpricedCandidates returns one RZ-CFG-056 finding for each candidate of
// the AIModel mr that its AIProvider does not price in the currency of the
// budget bd, which Route r holds.
func unpricedCandidates(b *hub.Bundle, mr *hub.Resource, bd currencyBudget, r *hub.Resource, files *tree.FileTable) diag.List {
	m, _ := hub.Object[v1alpha1.AIModel](mr)
	var ds diag.List
	for i := range m.Spec.Candidates {
		c := &m.Spec.Candidates[i]
		pr, ok := b.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: c.Provider})
		if !ok {
			continue
		}
		p, ok := hub.Object[v1alpha1.AIProvider](pr)
		if !ok || p == nil {
			continue
		}
		currency, priced := provider.Priced(&p.Spec, c.Model)
		if priced && currency == bd.currency {
			continue
		}
		what := "has no price for model " + diag.Quote(c.Model)
		if priced {
			what = "is priced in " + currency
		}
		path := diag.Path{diag.Field("spec"), diag.Field("candidates"), diag.Keyed("name", c.Name)}
		ds = append(ds, diag.Diagnostic{
			Code: validate.CodeCurrency, Severity: diag.SeverityError, Location: authoredAt(files, mr, path), Resource: mr.ResourceID(), Path: path,
			Message: "candidate " + diag.Quote(c.Name) + " " + what + ", but a Token Budget in " + bd.currency + " on a Route that reaches the AIModel charges its cost",
			Hint:    "no currency is converted: give AIProvider " + diag.Quote(c.Provider) + " an input and an output price for the model in " + bd.currency,
			Related: []diag.Related{
				{Location: bd.loc, Message: "budgeted in"},
				reachedFrom(r),
				{Location: authoredAt(files, pr, diag.Path{diag.Field("spec"), diag.Field("pricing")}), Message: "AIProvider " + diag.Quote(c.Provider) + " in"},
			},
		})
	}
	return ds
}

// tokenBudgets reads the currencies that the ai.token-budget Policies of a
// Bundle budget.
type tokenBudgets struct {
	b        *hub.Bundle
	files    *tree.FileTable
	byPolicy map[string][]currencyBudget
	// quotas are the currencies of the Consumer quotas of each name, each at
	// its first Consumer in canonical order; nil until one is read.
	quotas map[string][]currencyBudget
}

// of returns the budgets in currency of the chain c, one per currency: the
// first in chain order.
func (t *tokenBudgets) of(c *hub.Chain) []currencyBudget {
	var out []currencyBudget
	for _, es := range c.Client {
		for _, e := range es {
			if e.Type == v1alpha1.PolicyTypeAITokenBudget {
				out = appendCurrencies(out, t.policy(e.Policy)...)
			}
		}
	}
	return out
}

// appendCurrencies appends the budgets of add whose currency is not in out.
func appendCurrencies(out []currencyBudget, add ...currencyBudget) []currencyBudget {
	for _, bd := range add {
		if !slices.ContainsFunc(out, func(x currencyBudget) bool { return x.currency == bd.currency }) {
			out = append(out, bd)
		}
	}
	return out
}

// policy returns the budgets in currency of the ai.token-budget Policy
// name: those of its config.limits[], or those of the Consumer quotas that
// its config.consumerQuota names.
func (t *tokenBudgets) policy(name string) []currencyBudget {
	if out, ok := t.byPolicy[name]; ok {
		return out
	}
	var out []currencyBudget
	if r, ok := t.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name}); ok {
		if cfg, ok := r.Config.(*v1alpha1.AITokenBudgetConfig); ok && cfg != nil {
			for i, l := range cfg.Limits {
				if l.Currency != "" {
					path := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("limits"), diag.Index(i), diag.Field("currency")}
					out = appendCurrencies(out, currencyBudget{currency: l.Currency, loc: authoredAt(t.files, r, path)})
				}
			}
			if cfg.ConsumerQuota != "" {
				out = appendCurrencies(out, t.consumerQuotas()[cfg.ConsumerQuota]...)
			}
		}
	}
	t.byPolicy[name] = out
	return out
}

// consumerQuotas returns the budgets of the Consumer quotas with unit
// currency by quota name.
func (t *tokenBudgets) consumerQuotas() map[string][]currencyBudget {
	if t.quotas != nil {
		return t.quotas
	}
	t.quotas = map[string][]currencyBudget{}
	type quota struct{ name, currency string }
	seen := map[quota]bool{}
	for _, r := range t.b.Resources() {
		c, ok := hub.Object[v1alpha1.Consumer](r)
		if !ok || c == nil {
			continue
		}
		for i := range c.Spec.Quotas {
			q := &c.Spec.Quotas[i]
			if q.Unit != v1alpha1.QuotaUnitCurrency || q.Currency == "" || seen[quota{q.Name, q.Currency}] {
				continue
			}
			seen[quota{q.Name, q.Currency}] = true
			path := diag.Path{diag.Field("spec"), diag.Field("quotas"), diag.Keyed("name", q.Name), diag.Field("currency")}
			t.quotas[q.Name] = append(t.quotas[q.Name], currencyBudget{currency: q.Currency, loc: authoredAt(t.files, r, path)})
		}
	}
	return t.quotas
}

// authoredAt returns the location of path in r, or of its nearest ancestor
// that is authored: the start of r when none is.
func authoredAt(files *tree.FileTable, r *hub.Resource, path diag.Path) diag.Location {
	for i := len(path); i > 0; i-- {
		if n, ok := r.Tree.At(path[:i]); ok && n != nil && n.Style != tree.StyleDefaulted && n.Pos.Known() {
			return locate(files, r, n.Pos)
		}
	}
	return r.Source.Start
}

// holdsTokenBudget reports whether the effective chain c runs an
// ai.token-budget Policy, which attaches at Gateway and Route scope and so
// runs on the client leg.
func holdsTokenBudget(c *hub.Chain) bool {
	if c == nil {
		return false
	}
	for _, es := range c.Client {
		for _, e := range es {
			if e.Type == v1alpha1.PolicyTypeAITokenBudget {
				return true
			}
		}
	}
	return false
}

// reachedModels returns the AIModels that rt reaches: those that the
// ai.models of each ai Upstream in its upstreams or composition steps name,
// each once, in that order.
func reachedModels(b *hub.Bundle, rt *v1alpha1.Route) []*hub.Resource {
	var out []*hub.Resource
	seen := map[string]bool{}
	for _, name := range reachedUpstreams(rt) {
		u, ok := b.Upstream(name)
		if !ok || u == nil || u.Spec.Protocol != v1alpha1.UpstreamProtocolAI || u.Spec.AI == nil {
			continue
		}
		for _, ref := range u.Spec.AI.Models {
			if seen[ref.Name] {
				continue
			}
			seen[ref.Name] = true
			mr, ok := b.Get(hub.ID{Kind: v1alpha1.KindAIModel, Name: ref.Name})
			if !ok {
				continue
			}
			if m, ok := hub.Object[v1alpha1.AIModel](mr); ok && m != nil {
				out = append(out, mr)
			}
		}
	}
	return out
}

// reachedUpstreams returns the Upstreams a Route names in spec.upstreams
// and in its composition steps, each once, in that order.
func reachedUpstreams(rt *v1alpha1.Route) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, u := range rt.Spec.Upstreams {
		add(u.Name)
	}
	if c := rt.Spec.Composition; c != nil {
		for _, s := range c.Steps {
			add(s.Upstream)
		}
	}
	return out
}
