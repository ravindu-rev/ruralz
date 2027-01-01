// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/precedence"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes of the warnings that stage K adds.
const (
	// CodeUnreadStream is RZ-CFG-065: a moderation detector of an
	// ai.guardrail Policy reads no streamed answer.
	CodeUnreadStream = "RZ-CFG-065"
	// CodeMissedCalls is RZ-CFG-066: the mirrors of a Route miss unary calls,
	// since the Node cannot tell that these are unary.
	CodeMissedCalls = "RZ-CFG-066"
)

// chainRules is stage K: the effective-chain rules of b, whose effective
// Filter Chains are chains (docs/architecture/02-configuration-model.md,
// Figure 3). Two are about the AIModels that a Route whose chain holds an
// ai.token-budget Policy reaches: the output cap a Token Budget reserves
// (outputCaps) and the price it charges (budgetPrices). The third is about the
// streamed answers that a moderation detector does not read (unreadStreams), the
// fourth about the calls that the mirrors of a Route do not get (missedCalls),
// and the last about the Phases that a Route leaves out because it takes messages
// (unansweredPhases), where refused are the findings of stage I.
func (p *Pipeline) chainRules(b *hub.Bundle, chains map[string]*hub.Chain, refused diag.List, files *tree.FileTable) diag.List {
	return slices.Concat(
		outputCaps(b, chains, files), budgetPrices(b, chains, files), p.unreadStreams(b, chains, files), missedCalls(b, nil, files),
		unansweredPhases(b, chains, refused),
	)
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
			Code: validate.CodeOutputCap, Severity: diag.SeverityError, Location: loc, Resource: x.model.ResourceID(),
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

// unreadStreams returns the RZ-CFG-065 warnings. A moderation detector reads
// whole answers alone, so it misses a stream that the client gets as it arrives
// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks"). Each detector that
// misses the streams of a Route is one warning, with the first such Route in
// canonical order.
//
// A Route misses none where the Node holds its streams for one of its Policies
// (holdsStreams). A list that names a Policy which the Bundle lacks says nothing
// about that, so the Routes with such a list have no warning.
func (p *Pipeline) unreadStreams(b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable) diag.List {
	// left are the Policies with such detectors that have no warning yet.
	left := map[string]*hub.Resource{}
	for _, r := range b.Resources() {
		if cfg, ok := r.Config.(*v1alpha1.AIGuardrailConfig); ok && cfg != nil && !buffersStreams(cfg) && slices.ContainsFunc(cfg.Detectors, moderates) {
			left[r.Name] = r
		}
	}
	gw := b.Gateway()
	if len(left) == 0 || gw == nil || !hasPolicies(b, gw.Spec.Policies) {
		return nil
	}
	s := sites{cel: p.cel, reg: p.reg, cache: new(sync.Map)}
	var ds diag.List
	for _, r := range b.Resources() {
		rt, ok := hub.Object[v1alpha1.Route](r)
		c := chains[r.Name]
		if !ok || rt == nil || c == nil || !decodesAI(b, r.Name) || !hasPolicies(b, rt.Spec.Policies) {
			continue
		}
		// Every guardrail runs in onResponse, and so does each Policy that the Node
		// holds a stream for.
		runs := c.Client[phase.OnResponse]
		if slices.ContainsFunc(runs, func(e hub.Entry) bool { return s.holdsStreams(b, e) }) {
			continue
		}
		for _, e := range runs {
			if policy := left[e.Policy]; policy != nil {
				delete(left, e.Policy)
				ds = append(ds, unreadBy(policy, r, files)...)
			}
		}
	}
	return ds
}

// unreadBy returns one RZ-CFG-065 warning for each moderation detector of the
// ai.guardrail Policy, whose Route r gives the client its streams as they arrive.
func unreadBy(policy, r *hub.Resource, files *tree.FileTable) diag.List {
	cfg, _ := policy.Config.(*v1alpha1.AIGuardrailConfig)
	var ds diag.List
	for _, d := range cfg.Detectors {
		if !moderates(d) {
			continue
		}
		path := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("detectors"), diag.Keyed("name", d.Name)}
		ds = append(ds, diag.Diagnostic{
			Code: CodeUnreadStream, Severity: diag.SeverityWarning, Location: authoredAt(files, policy, path), Resource: policy.ResourceID(), Path: path,
			Message: "moderation detector " + diag.Quote(d.Name) + " reads no streamed answer, since streaming: incremental gives it to the client as it arrives",
			Hint:    "set streaming: buffer, so that the Node holds a stream until every detector has read it",
			Related: []diag.Related{{Location: r.Source.Start, Message: "run by Route " + strconv.Quote(r.Name) + " in"}},
		})
	}
	return ds
}

// moderates reports whether the detector d asks a provider for a moderation.
func moderates(d v1alpha1.GuardrailDetector) bool { return d.Moderation != nil }

// buffersStreams reports whether the ai.guardrail config cfg has the Node hold a
// streamed answer to its end.
func buffersStreams(cfg *v1alpha1.AIGuardrailConfig) bool {
	return cfg.Streaming != nil && *cfg.Streaming == v1alpha1.GuardrailStreamingBuffer
}

// holdsStreams reports whether the Node holds the streamed answers of a Route for
// the Policy of e, an entry of its client leg: for an ai.guardrail with streaming:
// buffer, and for any other Policy that reads the body of the response whole
// (registry.Registry.GatesResponse). Every guardrail of the Route reads them then.
func (s *sites) holdsStreams(b *hub.Bundle, e hub.Entry) bool {
	r, ok := b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: e.Policy})
	if !ok {
		return false
	}
	if cfg, ok := r.Config.(*v1alpha1.AIGuardrailConfig); ok {
		return cfg != nil && buffersStreams(cfg)
	}
	p, _ := hub.Object[v1alpha1.Policy](r)
	gates, err := s.reg.GatesResponse(registry.Attachment{Policy: p, Config: r.Config, Scope: e.Scope}, e.Phases, s)
	return err == nil && gates
}

// missedCalls returns the RZ-CFG-066 warnings, one for each Route whose mirrors get
// only the calls in Connect's unary form. Any other call is unary to a Node when the
// descriptors of every Upstream in upstreams say so, and a mirror gets no other calls
// (docs/architecture/09-traffic-management-and-resilience.md "Mirroring"). The warning is
// at the mirrors, and names the Upstreams without descriptors of what match.grpc names.
//
// Descriptors that are not at hand say nothing, as those of an image offline. The online
// stage asks again once they are, with the Bundle of the first run as before, and is told
// of the Upstreams alone that before did not give away. A Route with an Upstream that is
// missing, or that takes no gRPC calls, has a finding of its own.
func missedCalls(b, before *hub.Bundle, files *tree.FileTable) diag.List {
	var ds diag.List
	path := diag.Path{diag.Field("spec"), diag.Field("mirrors")}
	for _, r := range b.Resources() {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil || rt.Spec.Match.GRPC == nil || !copies(rt) {
			continue
		}
		calls := rt.Spec.Match.GRPC
		var (
			names   []string
			related []diag.Related
		)
		for _, e := range rt.Spec.Upstreams {
			up, ok := b.Upstream(e.Name)
			if !ok || up == nil || up.Spec.Protocol != v1alpha1.UpstreamProtocolGRPC {
				names = nil
				break
			}
			if !lacksCalls(b, up, calls) || before != nil && lacksCalls(before, up, calls) {
				continue
			}
			names = append(names, e.Name)
			if len(related) < maxListed {
				related = append(related, descriptorsOf(b, files, up))
			}
		}
		if len(names) == 0 {
			continue
		}
		what, has := "service "+quoted(calls.Service), "Upstream "+listed(names)+" has"
		if calls.Method != "" {
			what = "method " + quoted(calls.Method) + " of " + what
		}
		if len(names) > 1 {
			has = "Upstreams " + listed(names) + " have"
		}
		ds = append(ds, diag.Diagnostic{
			Code: CodeMissedCalls, Severity: diag.SeverityWarning, Location: authoredAt(files, r, path), Resource: r.ResourceID(), Path: path,
			Message: "mirrors get only the calls in Connect's unary form, since the Node cannot tell which others are unary: " + has + " no grpc.descriptors of " + what,
			Hint:    "pin a FileDescriptorSet that declares it as spec.grpc.descriptors of each Upstream in upstreams",
			Related: related,
		})
	}
	return ds
}

// copies reports whether a mirror of rt gets a share of its requests.
func copies(rt *v1alpha1.Route) bool {
	return slices.ContainsFunc(rt.Spec.Mirrors, func(m v1alpha1.RouteMirror) bool { return m.Percent == nil || *m.Percent > 0 })
}

// lacksCalls reports whether the grpc Upstream up of b is known to have no descriptors
// of the methods that calls matches.
func lacksCalls(b *hub.Bundle, up *v1alpha1.Upstream, calls *v1alpha1.GRPCMatch) bool {
	if up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil {
		return true
	}
	shared := validate.Descriptors(b, up)
	return shared != nil && !declares(shared.Set(), calls)
}

// declares reports whether set has a method that calls matches.
func declares(set *descriptor.Set, calls *v1alpha1.GRPCMatch) bool {
	if calls.Method != "" {
		return set.Method(calls.Service, calls.Method) != nil
	}
	s := set.Service(calls.Service)
	return s != nil && s.Len() > 0
}

// descriptorsOf is the related location of the Upstream up of b: the pin of its
// descriptors, or the resource without one.
func descriptorsOf(b *hub.Bundle, files *tree.FileTable, up *v1alpha1.Upstream) diag.Related {
	r, _ := b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: up.Metadata.Name})
	if up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil {
		return diag.Related{Location: r.Source.Start, Message: "declared in"}
	}
	pin := diag.Path{diag.Field("spec"), diag.Field("grpc"), diag.Field("descriptors")}
	return diag.Related{Location: authoredAt(files, r, pin), Message: "descriptors pinned in"}
}

// hasPolicies reports whether b has every Policy that refs name.
func hasPolicies(b *hub.Bundle, refs []v1alpha1.PolicyRef) bool {
	return !slices.ContainsFunc(refs, func(ref v1alpha1.PolicyRef) bool {
		_, ok := b.Policy(ref.Name)
		return !ok
	})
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

// unansweredPhases returns the RZ-CFG-064 warnings. Nobody gets the answer to a
// message, so a Policy does nothing in onResponse and onChunk on a Route with
// match.topic (docs/architecture/07-multi-protocol.md "Routes of an event
// source"). Each PolicyRef that attaches one which has such a Phase beside others
// is one warning, and that of the Gateway has the first Route that inherits it, in
// canonical order, as the related location.
//
// A Policy without another Phase, or that no message can run, is an error of stage
// I, one of refused, and has no warning beside it.
func unansweredPhases(b *hub.Bundle, chains map[string]*hub.Chain, refused diag.List) diag.List {
	type use struct{ route, policy string }
	errs := map[use]bool{}
	for _, d := range refused {
		if d.Code == precedence.CodeProtocol && d.Resource != nil && d.Resource.Kind == string(v1alpha1.KindRoute) && len(d.Path) > 2 {
			errs[use{route: d.Resource.Name, policy: d.Path[2].Key}] = true
		}
	}
	var (
		ds      diag.List
		gateway *hub.Resource
		told    = map[string]bool{} // the Policies of the Gateway with a warning
	)
	for _, r := range b.Resources() {
		if r.Kind == v1alpha1.KindGateway && gateway == nil {
			gateway = r // it sorts first
		}
		rt, ok := hub.Object[v1alpha1.Route](r)
		c := chains[r.Name]
		if !ok || rt == nil || c == nil || rt.Spec.Match.Topic == "" {
			continue
		}
		seen := map[string]bool{}
		for _, es := range c.Client {
			for _, e := range es {
				silent := e.Phases & phase.Of(phase.OnResponse, phase.OnChunk)
				inherited := e.Scope == phase.ScopeGateway
				if silent.Empty() || seen[e.Policy] || inherited && (told[e.Policy] || gateway == nil) || errs[use{route: r.Name, policy: e.Policy}] {
					continue
				}
				seen[e.Policy] = true
				names := make([]string, 0, 2)
				for _, p := range silent.Phases() {
					names = append(names, p.String())
				}
				d := diag.Diagnostic{
					Code: precedence.CodeProtocol, Severity: diag.SeverityWarning, Location: e.Ref, Resource: r.ResourceID(),
					Path: diag.Path{diag.Field("spec"), diag.Field("policies"), diag.Keyed("name", e.Policy)},
					Message: "Policy " + diag.Quote(e.Policy) + " (" + string(e.Type) + ") does nothing in " + strings.Join(names, " and ") +
						" on a Route with match.topic, since nobody gets the answer to a message",
				}
				if inherited {
					told[e.Policy] = true
					d.Resource = gateway.ResourceID()
					d.Hint = "name it in spec.excludePolicies of such a Route that needs nothing else of it"
					d.Related = []diag.Related{{Location: r.Source.Start, Message: "run by Route " + strconv.Quote(r.Name) + " in"}}
				}
				ds = append(ds, d)
			}
		}
	}
	return ds
}
