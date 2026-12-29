// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiUpstream checks what only an Upstream of protocol ai has: Policies that
// leave its AIProviders' credentials alone (RZ-CFG-057), one dialect behind each
// model of the native surface (RZ-CFG-055), and an output cap for each model of
// the openai surface, the default, that Anthropic serves (RZ-CFG-034).
func (u *unit) aiUpstream(sp *v1alpha1.UpstreamSpec) {
	if sp.Protocol != v1alpha1.UpstreamProtocolAI {
		return
	}
	u.providerAuth(sp.Policies)
	switch {
	case sp.AI == nil:
	case sp.AI.Surface != nil && *sp.AI.Surface == v1alpha1.AISurfaceNative:
		u.oneDialect(sp.AI.Models)
	default:
		u.outputCaps(sp.AI.Models)
	}
}

// upstreamAuthPrefix starts the Policy types that authenticate a Node to an
// Upstream.
const upstreamAuthPrefix = "auth.upstream-"

// providerAuth checks the Policies of an ai Upstream
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries"): the credentials of an AIProvider alone authenticate to a
// provider, so none is an auth.upstream-* Policy and no entry of a headers
// or transform.request one names a credential header. Stage J holds the CEL
// fields of these Policies to the same rule.
func (u *unit) providerAuth(refs []v1alpha1.PolicyRef) {
	const hint = "an AIProvider's credentials alone authenticate to it"
	for _, ref := range refs {
		u.w.charge(1)
		r, ok := u.ix.lookup(v1alpha1.KindPolicy, ref.Name)
		if !ok {
			continue
		}
		p, ok := hub.Object[v1alpha1.Policy](r)
		if !ok || p == nil {
			continue
		}
		at := specPath(diag.Field("policies"), diag.Keyed("name", ref.Name))
		if strings.HasPrefix(string(p.Spec.Type), upstreamAuthPrefix) {
			u.report(CodeCredentialHeader, at, "Policy "+quote(ref.Name)+" ("+string(p.Spec.Type)+") authenticates to an ai Upstream", hint,
				[]diag.Related{{Location: r.Source.Start, Message: "declared in"}})
			continue
		}
		for _, h := range namedHeaders(r.Config) {
			u.w.charge(1)
			if provider.CredentialHeader(h.name) {
				path := specPath(diag.Field("config")).Append(h.at...)
				u.report(CodeCredentialHeader, at, "Policy "+quote(ref.Name)+" ("+string(p.Spec.Type)+") names the credential header "+
					quote(h.name)+" on an ai Upstream", hint, []diag.Related{{Location: u.in(r, path), Message: "named in"}})
			}
		}
	}
}

// namedHeader is an entry of a Policy that names a header field, with its
// path below spec.config.
type namedHeader struct {
	name string
	at   []diag.PathElem
}

// namedHeaders returns the entries of a headers or transform.request config
// that name a header field, in document order.
func namedHeaders(config any) []namedHeader {
	var out []namedHeader
	switch cfg := config.(type) {
	case *v1alpha1.HeadersConfig:
		if cfg == nil {
			return nil
		}
		side := func(field string, set, add, remove []string) {
			for _, name := range set {
				out = append(out, namedHeader{name, []diag.PathElem{diag.Field(field), diag.Field("set"), diag.Keyed("name", name)}})
			}
			for i, name := range add {
				out = append(out, namedHeader{name, []diag.PathElem{diag.Field(field), diag.Field("add"), diag.Index(i), diag.Field("name")}})
			}
			for _, name := range remove {
				out = append(out, namedHeader{name, []diag.PathElem{diag.Field(field), diag.Field("remove"), diag.Item(name)}})
			}
		}
		if q := cfg.Request; q != nil {
			side("request", requestNames(q.Set), requestNames(q.Add), q.Remove)
		}
		if p := cfg.Response; p != nil {
			side("response", responseNames(p.Set), responseNames(p.Add), p.Remove)
		}
	case *v1alpha1.TransformRequestConfig:
		if cfg == nil {
			return nil
		}
		for i, e := range cfg.Set {
			if e.Target == v1alpha1.TransformRequestTargetHeader {
				out = append(out, namedHeader{e.Name, []diag.PathElem{diag.Field("set"), diag.Index(i), diag.Field("name")}})
			}
		}
		for i, e := range cfg.Remove {
			if e.Target == v1alpha1.TransformRequestTargetHeader {
				out = append(out, namedHeader{e.Name, []diag.PathElem{diag.Field("remove"), diag.Index(i), diag.Field("name")}})
			}
		}
	default:
	}
	return out
}

// requestNames returns the header names of request entries.
func requestNames(entries []v1alpha1.HeaderRequestSet) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

// responseNames returns the header names of response entries.
func responseNames(entries []v1alpha1.HeaderResponseSet) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

// oneDialect checks that the candidates of each AIModel behind the native
// surface speak one dialect, since a native body is forwarded as it came
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough"). It is one
// finding per model, at the first candidate that differs from the first.
func (u *unit) oneDialect(models []v1alpha1.AIModelRef) {
	for _, ref := range models {
		u.w.charge(1)
		r, ok := u.ix.lookup(v1alpha1.KindAIModel, ref.Name)
		if !ok {
			continue
		}
		m, ok := hub.Object[v1alpha1.AIModel](r)
		if !ok || m == nil {
			continue
		}
		candidate := func(name string) diag.Location {
			return u.in(r, specPath(diag.Field("candidates"), diag.Keyed("name", name)))
		}
		first := ""
		var dialect v1alpha1.AIDialect
		for i := range m.Spec.Candidates {
			c := &m.Spec.Candidates[i]
			_, p := u.provider(c.Provider)
			if p == nil {
				continue
			}
			if first == "" {
				first, dialect = c.Name, p.Dialect
				continue
			}
			if p.Dialect == dialect {
				continue
			}
			u.report(CodeDialects, specPath(diag.Field("ai"), diag.Field("models"), diag.Keyed("name", ref.Name)),
				"AIModel "+quote(ref.Name)+" has candidate "+quote(first)+" of dialect "+string(dialect)+" and candidate "+quote(c.Name)+
					" of dialect "+string(p.Dialect)+", and ai.surface native forwards a request as it came",
				"give the model candidates of one dialect, or serve it with ai.surface openai, which translates", []diag.Related{
					{Location: candidate(c.Name), Message: "candidate declared in"},
					{Location: candidate(first), Message: "first candidate declared in"},
				})
			break
		}
	}
}

// outputCaps checks that each AIModel behind the openai surface that has a
// candidate of dialect anthropic sets limits.maxOutputTokens
// (docs/architecture/06-ai-llm-gateway.md "OpenAI-compatible façade"): Anthropic
// refuses a request without a cap, which an OpenAI client may leave out. It is one
// finding per model, at the first such candidate.
func (u *unit) outputCaps(models []v1alpha1.AIModelRef) {
	for _, ref := range models {
		u.w.charge(1)
		r, ok := u.ix.lookup(v1alpha1.KindAIModel, ref.Name)
		if !ok {
			continue
		}
		m, ok := hub.Object[v1alpha1.AIModel](r)
		if !ok || m == nil || m.Spec.Limits != nil && m.Spec.Limits.MaxOutputTokens != nil {
			continue
		}
		for i := range m.Spec.Candidates {
			c := &m.Spec.Candidates[i]
			if _, p := u.provider(c.Provider); p == nil || p.Dialect != v1alpha1.AIDialectAnthropic {
				continue
			}
			u.report(CodeOutputCap, specPath(diag.Field("ai"), diag.Field("models"), diag.Keyed("name", ref.Name)),
				"AIModel "+quote(ref.Name)+" sets no limits.maxOutputTokens, and its candidate "+quote(c.Name)+
					" has dialect anthropic, which refuses a request without a cap; a client of ai.surface openai may leave it out",
				"set limits.maxOutputTokens on the AIModel", []diag.Related{
					{Location: u.in(r, specPath(diag.Field("limits"))), Message: "AIModel declared in"},
					{Location: u.in(r, specPath(diag.Field("candidates"), diag.Keyed("name", c.Name))), Message: "candidate declared in"},
				})
			break
		}
	}
}

// dialectServes checks that the AIProvider name, which the field at path
// asks for an operation, has a dialect that offers it (RZ-CFG-005).
func (u *unit) dialectServes(path diag.Path, name, operation, dialects string, serves func(v1alpha1.AIDialect) bool) {
	r, p := u.provider(name)
	if p == nil || serves(p.Dialect) {
		return
	}
	u.report(CodeSchema, path, "AIProvider "+quote(name)+" has dialect "+string(p.Dialect)+", which has no "+operation+" operation",
		"use an AIProvider of dialect "+dialects, []diag.Related{{Location: u.in(r, specPath(diag.Field("dialect"))), Message: "dialect set in"}})
}
