// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// credentialRead is a CEL field of a Policy that reads credential headers
// of the request.
type credentialRead struct {
	// loc is the location of the field.
	loc diag.Location
	// names are the headers it names, as it writes them.
	names []string
}

// credentialReads adds the RZ-CFG-057 findings of Upstream r when its
// protocol is ai: one for each credential header that a CEL field of a
// Policy in its spec.policies reads from request.headers by a constant
// name, at the PolicyRef, with the field as a related location. The
// credentials of an AIProvider alone authenticate to a provider, and no
// expression sees them (docs/architecture/06-ai-llm-gateway.md "Credentials
// and trust boundaries"). Stage H holds the other fields of these Policies
// to the same rule, whether a Route reaches the Upstream or not, as here.
func (j *celStage) credentialReads(w *worker, out *celResult, r *hub.Resource) error {
	up, ok := hub.Object[v1alpha1.Upstream](r)
	if !ok || up == nil || up.Spec.Protocol != v1alpha1.UpstreamProtocolAI {
		return nil
	}
	for _, ref := range up.Spec.Policies {
		pr, ok := j.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: ref.Name})
		if !ok {
			continue
		}
		p, ok := hub.Object[v1alpha1.Policy](pr)
		if !ok || p == nil {
			continue
		}
		reads, err := j.credentialReadsOf(w, pr, p)
		if err != nil {
			return err
		}
		for _, rd := range reads {
			for _, name := range rd.names {
				path := diag.Path{diag.Field("spec"), diag.Field("policies"), diag.Keyed("name", ref.Name)}
				out.ds = append(out.ds, diag.Diagnostic{
					Code: validate.CodeCredentialHeader, Severity: diag.SeverityError, Location: authoredAt(j.files, r, path), Resource: r.ResourceID(), Path: path,
					Message: "Policy " + diag.Quote(ref.Name) + " (" + string(p.Spec.Type) + ") reads the credential header " + diag.Quote(name) + " on an ai Upstream",
					Hint:    "an AIProvider's credentials alone authenticate to it",
					Related: []diag.Related{{Location: rd.loc, Message: "read in"}},
				})
			}
		}
	}
	return nil
}

// credentialReadsOf returns the CEL fields of Policy p, of resource r, that
// read a credential header when p attaches to an Upstream, in document
// order, once per run. A field that does not check there has a finding of
// its own, and so has the attachment of a Policy whose type does not attach
// to an Upstream: neither is one here.
func (j *celStage) credentialReadsOf(w *worker, r *hub.Resource, p *v1alpha1.Policy) ([]credentialRead, error) {
	key := "credentials\x00" + r.Name
	if v, ok := j.cache.Load(key); ok {
		reads, _ := v.([]credentialRead)
		return reads, nil
	}
	e, ok := j.p.reg.Lookup(p.Spec.Type)
	if !ok {
		return nil, fmt.Errorf("pipeline: Policy %s: %w %q", r.Name, registry.ErrUnknownType, p.Spec.Type)
	}
	if r.Tree == nil {
		return nil, nil
	}
	var pluginPhases []v1alpha1.Phase
	if p.Spec.Type == v1alpha1.PolicyTypePlugin {
		if pl, ok := j.b.Plugin(p.Spec.Plugin); ok {
			pluginPhases = pl.Spec.Phases
		}
	}
	at := registry.Attachment{Policy: p, Config: r.Config, Scope: phase.ScopeUpstream, PluginPhases: pluginPhases}
	phases, err := j.p.reg.Phases(at, j.p.body)
	var se *registry.ScopeError
	switch {
	case errors.As(err, &se):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("pipeline: Policy %s at %s scope: %w", r.Name, at.Scope, err)
	case phases.Empty():
		phases = e.UpstreamPhases
	default:
	}
	var reads []credentialRead
	err = j.fields(r, p.Spec.Type, func(f field, place expr.PlaceID) error {
		refs, err := j.sites.References(j.sites.policySite(r, p, place, f.path, at.Scope, phases), f.node.Text)
		w.yield()
		if err == nil {
			names := slices.DeleteFunc(slices.Clone(refs.RequestHeaders), func(name string) bool { return !provider.CredentialHeader(name) })
			if len(names) > 0 {
				reads = append(reads, credentialRead{loc: f.loc, names: names})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	j.cache.Store(key, reads)
	return reads, nil
}
