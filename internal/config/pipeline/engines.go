// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// phaseOracle is the BodyOracle stages I and J pass to Phase selection:
// the CEL compiler for authz.cel rules, and the binary's Engines for the
// inline policies of authz.opa and authz.cedar (registry.EngineBody).
type phaseOracle struct {
	cel     expr.Compiler
	engines hub.Engines
}

var (
	_ registry.BodyOracle = phaseOracle{}
	_ registry.EngineBody = phaseOracle{}
)

// ReferencesRequestBody asks the CEL compiler.
func (o phaseOracle) ReferencesRequestBody(src string) (bool, error) {
	return o.cel.ReferencesRequestBody(src)
}

// EngineReadsBody asks the Engine of t; a type without one is a fault of
// the binary, never a guess.
func (o phaseOracle) EngineReadsBody(t v1alpha1.PolicyType, cfg any) (bool, error) {
	e, ok := o.engines[t]
	if !ok || e == nil {
		return false, errors.Join(registry.ErrNoBodyOracle, errors.New("pipeline: no Engine for "+string(t)))
	}
	return e.ReadsRequestBody(cfg)
}

// enginePolicy is one authz.opa or authz.cedar Policy some effective chain
// runs.
type enginePolicy struct {
	r      *hub.Resource
	engine hub.Engine
}

// enginePolicies returns the authz.opa and authz.cedar Policies some
// effective chain of chains runs, in canonical order by name, each with
// its Engine. A type without an Engine is a fault of the binary.
func (p *Pipeline) enginePolicies(b *hub.Bundle, chains map[string]*hub.Chain) ([]enginePolicy, error) {
	attached := attachmentsOf(b, chains, nil)
	var out []enginePolicy
	for _, name := range slices.Sorted(maps.Keys(attached)) {
		r, ok := b.Get(tree.ID{Kind: v1alpha1.KindPolicy, Name: name})
		if !ok {
			continue
		}
		pol, ok := hub.Object[v1alpha1.Policy](r)
		if !ok || pol == nil {
			continue
		}
		t := pol.Spec.Type
		if t != v1alpha1.PolicyTypeAuthzOPA && t != v1alpha1.PolicyTypeAuthzCedar {
			continue
		}
		e, ok := p.engines[t]
		if !ok || e == nil {
			return nil, errors.New("pipeline: no Engine for " + string(t) + ": every binary passes checks.Engines()")
		}
		out = append(out, enginePolicy{r: r, engine: e})
	}
	return out, nil
}

// compileEngines is stage J's engine half: it compiles the inline policies
// of every authz.opa and authz.cedar Policy some effective chain runs
// (hub.Engine.Inline), and checks the Revision-wide ceiling over the
// distinct engines in canonical order of their Policies, reporting it once,
// at the Policy whose engine passes it (RZ-CFG-046). It returns the
// compiled engines by Policy name and the findings, located at the config
// fields; the error is ctx's or a fault of the binary.
func (p *Pipeline) compileEngines(ctx context.Context, b *hub.Bundle, chains map[string]*hub.Chain, files *tree.FileTable) (map[string]*hub.CompiledEngine, diag.List, error) {
	pols, err := p.enginePolicies(b, chains)
	if err != nil || len(pols) == 0 {
		return nil, nil, err
	}
	compiled := make([]*hub.CompiledEngine, len(pols))
	found := make([][]hub.EngineFinding, len(pols))
	var (
		mu    sync.Mutex
		fault error
	)
	if err := p.parallel(ctx, len(pols), func(_ *worker, i int) {
		ce, fs, err := pols[i].engine.Inline(ctx, pols[i].r.Config)
		if err != nil {
			mu.Lock()
			fault = cmpOrErr(fault, err)
			mu.Unlock()
			return
		}
		compiled[i], found[i] = ce, fs
	}); err != nil {
		return nil, nil, err
	}
	if fault != nil {
		return nil, nil, fault
	}
	out := map[string]*hub.CompiledEngine{}
	var ds diag.List
	var total hub.UsageTotal
	over := false
	for i, pe := range pols {
		ds = append(ds, engineDiagnostics(files, pe.r, found[i])...)
		ce := compiled[i]
		if ce == nil {
			continue
		}
		out[pe.r.Name] = ce
		if total.Add(ce.Usage) && !over {
			if msg := total.Over(); msg != "" {
				over = true
				ds = append(ds, engineDiagnostics(files, pe.r, []hub.EngineFinding{{Code: hub.CodeEngineLimit, Message: msg}})...)
			}
		}
	}
	return out, ds, nil
}

// cmpOrErr keeps the first error.
func cmpOrErr(first, err error) error {
	if first != nil {
		return first
	}
	return err
}

// engineDiagnostics locates engine findings of the Policy r under its
// spec.config.
func engineDiagnostics(files *tree.FileTable, r *hub.Resource, fs []hub.EngineFinding) diag.List {
	if len(fs) == 0 {
		return nil
	}
	ds := make(diag.List, 0, len(fs))
	for _, f := range fs {
		p := diag.Path{diag.Field("spec"), diag.Field("config")}.Append(f.Path...)
		ds = append(ds, diag.Diagnostic{
			Code: f.Code, Severity: diag.SeverityError, Location: locatePath(files, r, p), Resource: r.ResourceID(),
			Path: p, Message: f.Message, Hint: f.Hint, SignatureFailed: f.SignatureFailed,
		})
	}
	return ds
}

// locatePath locates p in r's tree: the node at p, else its deepest
// ancestor in the tree, else r's start.
func locatePath(files *tree.FileTable, r *hub.Resource, p diag.Path) diag.Location {
	if r.Tree == nil {
		return r.Source.Start
	}
	for n := len(p); n >= 0; n-- {
		if node, ok := r.Tree.At(p[:n]); ok && node != nil {
			return locate(files, r, node.Pos)
		}
	}
	return r.Source.Start
}

// onlineEngines is the online stage's engine half: it fetches the policy
// artifact of every authz.opa and authz.cedar Policy some effective chain
// of v runs that names a bundle, each reference once, through
// Options.PolicyArtifacts, compiles its layers (hub.Engine.Artifact) and
// checks the Revision-wide ceiling over every distinct engine, inline and
// fetched, in canonical order of their Policies. A fetch failure is
// RZ-CFG-054 at the Policy's bundle, as is a run without PolicyArtifacts.
// The fetched engines join v.Engines by Policy name.
func (p *Pipeline) onlineEngines(ctx context.Context, v *hub.Validated) (diag.List, error) {
	pols, err := p.enginePolicies(v.Bundle, v.Chains)
	if err != nil || len(pols) == 0 {
		return nil, err
	}
	type fetched struct {
		layers []hub.PolicyLayer
		err    error
	}
	refs := map[string]*fetched{}
	var order []string
	for _, pe := range pols {
		if ref, ok := hub.EngineBundle(pe.r.Config); ok {
			if _, seen := refs[ref]; !seen {
				refs[ref] = &fetched{}
				order = append(order, ref)
			}
		}
	}
	if len(order) == 0 {
		return nil, nil
	}
	if p.artifacts != nil {
		if err := p.parallel(ctx, len(order), func(_ *worker, i int) {
			f := refs[order[i]]
			f.layers, f.err = p.artifacts.Fetch(ctx, order[i])
		}); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if v.Engines == nil {
		v.Engines = map[string]*hub.CompiledEngine{}
	}
	var ds diag.List
	var total hub.UsageTotal
	over := false
	for _, pe := range pols {
		ce := v.Engines[pe.r.Name]
		if ref, ok := hub.EngineBundle(pe.r.Config); ok {
			ce = nil
			var fs []hub.EngineFinding
			f := refs[ref]
			switch {
			case p.artifacts == nil:
				fs = []hub.EngineFinding{{
					Code: hub.CodeEngineArtifact, Path: diag.Path{diag.Field("bundle")},
					Message: "policy artifact " + ref + " cannot be fetched: this run has no registry access",
				}}
			case f.err != nil:
				fs = []hub.EngineFinding{fetchFinding(ref, f.err)}
			default:
				var err error
				if ce, fs, err = pe.engine.Artifact(ctx, pe.r.Config, f.layers); err != nil {
					return nil, err
				}
			}
			ds = append(ds, engineDiagnostics(nil, pe.r, fs)...)
			if ce != nil {
				v.Engines[pe.r.Name] = ce
			}
		}
		if ce != nil && total.Add(ce.Usage) && !over {
			if msg := total.Over(); msg != "" {
				over = true
				ds = append(ds, engineDiagnostics(nil, pe.r, []hub.EngineFinding{{Code: hub.CodeEngineLimit, Message: msg}})...)
			}
		}
	}
	return ds, nil
}

// fetchFinding is the RZ-CFG-054 finding of a policy artifact ref that
// could not be fetched: as the fetch reports a deterministic failure, or
// the registry not answering.
func fetchFinding(ref string, err error) hub.EngineFinding {
	msg := "policy artifact " + ref + ": " + err.Error()
	if code, ok := errcode.CodeOf(err); !ok || code != hub.CodeEngineArtifact {
		msg = "policy artifact " + ref + " is unavailable: " + err.Error()
	}
	return hub.EngineFinding{Code: hub.CodeEngineArtifact, Path: diag.Path{diag.Field("bundle")}, Message: msg, SignatureFailed: hub.SignatureFailed(err)}
}
