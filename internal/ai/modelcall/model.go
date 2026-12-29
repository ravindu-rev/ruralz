// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Provider is an AIProvider as a snapshot holds it. It never changes, so any
// number of requests read it at once, as they do a Model and a Candidate.
type Provider struct {
	// Name is the metadata.name of the AIProvider, and Spec its spec, whose
	// Region says where it processes data.
	Name string
	Spec *v1alpha1.AIProviderSpec
	// Prices is the table of spec.pricing. Without pricing it has no model.
	Prices *price.Table
}

// NewProvider reads the pricing of an AIProvider. An error names a price that
// validation refuses first (RZ-CFG-005).
func NewProvider(name string, spec *v1alpha1.AIProviderSpec) (*Provider, error) {
	prices, err := price.NewTable(spec.Pricing)
	if err != nil {
		return nil, fmt.Errorf("AIProvider %s: %w", name, err)
	}
	return &Provider{Name: name, Spec: spec, Prices: prices}, nil
}

// Candidate is one entry of the candidates of an AIModel. A pointer to it stands
// for the candidate as long as its snapshot lives; the names of the AIModel and
// of the candidate stand for it across Revisions.
type Candidate struct {
	// Index is its place in the list, which is the order of the strategy
	// fallback.
	Index int
	Name  string
	// Provider is the account that it calls, and Model the name under which that
	// knows the model.
	Provider *Provider
	Model    string
	// Weight is that of the strategy weighted, 1 where the Bundle sets none.
	Weight int32
	// When is its condition over the Base variables, ai and region, and nil for
	// a candidate without one.
	When expr.Program
	// Ratio is the tokenEstimate of its provider for the model.
	Ratio estimate.Ratio
	// Price holds its prices, and is nil where the provider has none for it.
	Price *price.Model
}

// Currency returns the currency of the prices of c, and "" for a candidate
// without any.
func (c *Candidate) Currency() string {
	if c.Price == nil {
		return ""
	}
	return c.Provider.Prices.Currency()
}

// Model is an AIModel as a snapshot holds it.
type Model struct {
	// Name is the metadata.name of the AIModel, which clients name.
	Name string
	Spec *v1alpha1.AIModelSpec
	// Candidates are in the order of the Bundle.
	Candidates []*Candidate
	// Ratio is the largest one of the candidates, at which the input of a
	// request is estimated (docs/architecture/06-ai-llm-gateway.md
	// "Authoritative usage and estimates").
	Ratio estimate.Ratio
}

// NewModel puts an AIModel together from its spec, the providers by their names
// and the conditions of its candidates, one for each in their order, nil for one
// without a condition; conditions is nil where no candidate has one. An error
// names what validation refuses first.
func NewModel(name string, spec *v1alpha1.AIModelSpec, providers map[string]*Provider, conditions []expr.Program) (*Model, error) {
	m := &Model{Name: name, Spec: spec}
	for i, c := range spec.Candidates {
		p := providers[c.Provider]
		if p == nil {
			return nil, fmt.Errorf("AIModel %s: candidate %s: there is no AIProvider %s", name, c.Name, c.Provider)
		}
		ratio, err := estimate.RatioOf(p.Spec.TokenEstimate, c.Model)
		if err != nil {
			return nil, fmt.Errorf("AIModel %s: candidate %s: AIProvider %s: %w", name, c.Name, c.Provider, err)
		}
		out := &Candidate{Index: i, Name: c.Name, Provider: p, Model: c.Model, Weight: 1, Ratio: ratio}
		if c.Weight != nil {
			out.Weight = *c.Weight
		}
		if i < len(conditions) {
			out.When = conditions[i]
		}
		if prices, ok := p.Prices.Model(c.Model); ok {
			out.Price = prices
		}
		m.Candidates = append(m.Candidates, out)
		m.Ratio = max(m.Ratio, ratio)
	}
	return m, nil
}

// MaxInputTokens returns limits.maxInputTokens, and 0 where the model sets none.
func (m *Model) MaxInputTokens() int64 {
	if l := m.Spec.Limits; l != nil && l.MaxInputTokens != nil {
		return *l.MaxInputTokens
	}
	return 0
}

// MaxOutputTokens returns limits.maxOutputTokens, and nil where the model sets
// none.
func (m *Model) MaxOutputTokens() *int64 {
	if l := m.Spec.Limits; l != nil {
		return l.MaxOutputTokens
	}
	return nil
}

// Semantic returns the parameters that cache.semantic of an AIModel sets: how similar
// two questions have to be at least for one answer, and how long an answer serves. It
// is false for a model without cache.semantic, whose answers the Semantic Cache never
// keeps (docs/architecture/06-ai-llm-gateway.md "Semantic Cache").
func Semantic(spec *v1alpha1.AIModelSpec) (similarity float64, ttl time.Duration, ok bool) {
	if spec.Cache == nil || spec.Cache.Semantic == nil {
		return 0, 0, false
	}
	s := spec.Cache.Semantic
	return s.SimilarityThreshold, time.Duration(s.TTL), true
}

// budgetedAttempts is how many attempts one request may make on a Route with an
// ai.token-budget where its model sets no limits.maxAttempts, since each one
// that loses its usage costs all of R (docs/architecture/06-ai-llm-gateway.md
// "Model routing").
const budgetedAttempts = 2

// MaxAttempts returns how many attempts one request for the model may make over
// all candidates and their retries, budgeted on a Route with an ai.token-budget,
// and 0 where nothing but retries and the number of candidates bounds them.
func (m *Model) MaxAttempts(budgeted bool) int {
	switch l := m.Spec.Limits; {
	case l != nil && l.MaxAttempts != nil:
		return int(*l.MaxAttempts)
	case budgeted:
		return budgetedAttempts
	default:
		return 0
	}
}

// ContentPolicyFallback reports whether a refusal for the content policy of one
// provider moves the request on to the next candidate.
func (m *Model) ContentPolicyFallback() bool {
	return m.Spec.ContentPolicyFallback != nil && *m.Spec.ContentPolicyFallback
}

// CaptureContent reports whether the prompts and completions of the model are
// recorded on the spans of its attempts.
func (m *Model) CaptureContent() bool {
	return m.Spec.CaptureContent != nil && *m.Spec.CaptureContent
}

// Dialect returns the dialect that all candidates of the model share behind
// surface: native, which validation demands of them (RZ-CFG-055). Behind the façade it
// is that of the first one.
func (m *Model) Dialect() v1alpha1.AIDialect {
	if len(m.Candidates) == 0 {
		return ""
	}
	return m.Candidates[0].Provider.Spec.Dialect
}

// Upstream is an ai Upstream as a snapshot holds it.
type Upstream struct {
	// Name is the metadata.name of the Upstream.
	Name string
	// Surface is spec.ai.surface, and Dialect the one of the API that it has: openai
	// behind the façade, and that of the first model behind surface: native, where
	// other models may add the APIs of theirs.
	Surface v1alpha1.AISurface
	Dialect v1alpha1.AIDialect
	// Models are those of spec.ai.models, in their order.
	Models []*Model
}

// Model returns the model that a client may name, and nil for any other name.
func (u *Upstream) Model(name string) *Model {
	for _, m := range u.Models {
		if m.Name == name {
			return m
		}
	}
	return nil
}

// Endpoint returns the endpoint that a request with this method and escaped path
// addresses. Behind surface: native it is one of the first model whose API has the
// operation (docs/architecture/06-ai-llm-gateway.md "Native passthrough"). The error is
// that of dialect.Match, for an API that knows the path if there is one.
func (u *Upstream) Endpoint(method, path string) (dialect.Endpoint, error) {
	at, fault := dialect.Match(u.Dialect, method, path)
	if fault == nil || u.Surface != v1alpha1.AISurfaceNative {
		return at, fault
	}
	for _, m := range u.Models {
		e, err := dialect.Match(m.Dialect(), method, path)
		if err == nil {
			return e, nil
		}
		if at.Operation == 0 && e.Operation != 0 {
			at, fault = e, err
		}
	}
	return at, fault
}

// Speaks returns the dialect of the model that a request names, and "" where it is none
// of the Upstream: what dialect.Options.Dialect asks for.
func (u *Upstream) Speaks(named func(model string) bool) v1alpha1.AIDialect {
	for _, m := range u.Models {
		if named(m.Name) {
			return m.Dialect()
		}
	}
	return ""
}

// Decode reads a request in the format of the surface, behind surface: native in the
// dialect of the model that it names, unless o says of which. Its errors are those of
// dialect.Decode and dialect.DecodeFacade.
func (u *Upstream) Decode(in dialect.Input, o dialect.Options) (*dialect.Request, error) {
	if u.Surface != v1alpha1.AISurfaceNative {
		return dialect.DecodeFacade(in, o)
	}
	e, err := u.Endpoint(in.Method, in.Path)
	if err != nil {
		return nil, err
	}
	if o.Dialect == nil {
		o.Dialect = u.Speaks
	}
	return dialect.Decode(e.Dialect, in, o)
}

// Drafts returns the operations with a body that a request with this escaped path may ask
// u for, "" for a path that nobody knows yet: those of the façade or, behind surface:
// native, of every API that its models have. There is none for a path that u does not
// serve.
func (u *Upstream) Drafts(path string) []dialect.Draft {
	if u.Surface != v1alpha1.AISurfaceNative {
		return dialect.Drafts(u.Dialect, true, path)
	}
	var out []dialect.Draft
	for _, m := range u.Models {
		for _, d := range dialect.Drafts(m.Dialect(), false, path) {
			if !slices.Contains(out, d) {
				out = append(out, d)
			}
		}
	}
	return out
}

// Ratio returns the largest tokenEstimate ratio among the candidates of its
// models.
func (u *Upstream) Ratio() estimate.Ratio {
	var r estimate.Ratio
	for _, m := range u.Models {
		r = max(r, m.Ratio)
	}
	return r
}

// MaxInputTokens returns the largest limits.maxInputTokens of its models, and 0 where
// none sets one.
func (u *Upstream) MaxInputTokens() int64 {
	n := int64(0)
	for _, m := range u.Models {
		n = max(n, m.MaxInputTokens())
	}
	return n
}

// Share returns what a Token Budget reserves for a step of a composition that
// calls u, before the step has a request: input estimated tokens, the largest
// limits.maxOutputTokens of its models, and the candidates of them all
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route"). A
// model without that limit adds nothing: validation refuses one that a Token
// Budget reaches (RZ-CFG-034).
func (u *Upstream) Share(input int64) Share {
	s := Share{Input: input}
	for _, m := range u.Models {
		if c := m.MaxOutputTokens(); c != nil {
			s.Output = max(s.Output, *c)
		}
		s.Candidates = append(s.Candidates, m.Candidates...)
	}
	return s
}
