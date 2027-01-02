// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ErrTransient accompanies the findings of a compile whose every finding
// is transient in the validation gate
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Validation
// gate") for a reason its code alone does not tell: a Plugin artifact
// whose registry did not answer or that needs a later ABI level, a compile
// or an instantiation that timed out, and compiled code that older
// snapshots hold. The Revision does not reproduce them, so the activation
// retries it with backoff in file mode and a Nack carries class transient
// in Control mode.
var ErrTransient = errors.New("compile: every finding is transient")

// ErrArtifactsUnavailable is the ErrTransient of a compile whose every
// finding is a policy artifact the registry did not answer for
// (RZ-CFG-054), while a digest mismatch or a signature that does not pass
// stays refused (docs/architecture/03-data-plane.md "Sources,
// Last-Known-Good and Drain").
var ErrArtifactsUnavailable = fmt.Errorf("%w: a policy artifact's registry did not answer", ErrTransient)

// Retainer is implemented by the PolicyArtifacts that cache: after an
// activation, the Compiled snapshot keeps the entries of the policy
// artifacts, the Plugin images and the pinned content its Revision names, a
// pinned file by its digest, and drops the rest.
type Retainer interface {
	Retain(ctx context.Context, refs []string)
}

// policyEngines is step 1's half for policy artifacts and the engines'
// ceiling (docs/architecture/03-data-plane.md "Activation"): it fetches
// the policy artifact of every attached authz.opa and authz.cedar Policy
// that names a bundle, each reference once, verified under the Plugin
// trust policy (Deps.PolicyArtifacts), compiles it through the Policy
// type's Engine, and checks the Revision-wide ceiling over every distinct
// engine, inline from stage J or fetched, in canonical order of their
// Policies (RZ-CFG-046). It fills b.engines for the Filters and returns
// the findings; ErrArtifactsUnavailable joins them when every one is a
// registry that did not answer. The error is otherwise ctx's or a fault's.
func (b *build) policyEngines(ctx context.Context) (diag.List, error) {
	var names []string
	seen := map[string]bool{}
	for _, a := range b.atts {
		t := a.pol.Spec.Type
		if (t == v1alpha1.PolicyTypeAuthzOPA || t == v1alpha1.PolicyTypeAuthzCedar) && !seen[a.key.policy] {
			seen[a.key.policy] = true
			names = append(names, a.key.policy)
		}
	}
	slices.Sort(names)
	b.engines = map[string]*hub.CompiledEngine{}
	if len(names) == 0 {
		return nil, nil
	}
	type fetched struct {
		layers []hub.PolicyLayer
		err    error
	}
	refs := map[string]*fetched{}
	var order []string
	for _, n := range names {
		r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: n})
		if ref, ok := hub.EngineBundle(r.Config); ok && refs[ref] == nil {
			refs[ref] = &fetched{}
			order = append(order, ref)
		}
	}
	if b.c.d.PolicyArtifacts != nil && len(order) > 0 {
		fetches, fctx := goroutine.NewGroup(ctx)
		sem := make(chan struct{}, max(1, b.c.workers))
		for _, ref := range order {
			f := refs[ref]
			fetches.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				f.layers, f.err = b.c.d.PolicyArtifacts.Fetch(fctx, ref)
			})
		}
		fetches.Wait()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.artifacts = order
	var ds diag.List
	var total hub.UsageTotal
	over, unavailable, deterministic := false, 0, 0
	for _, n := range names {
		r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: n})
		pol, _ := hub.Object[v1alpha1.Policy](r)
		ce := b.v.Engines[n]
		if ref, ok := hub.EngineBundle(r.Config); ok {
			ce = nil
			var fs []hub.EngineFinding
			f := refs[ref]
			e := b.c.d.Engines[pol.Spec.Type]
			switch {
			case e == nil:
				return nil, errors.New("compile: no Engine for " + string(pol.Spec.Type) + ": the Node passes checks.Engines()")
			case b.c.d.PolicyArtifacts == nil:
				fs = []hub.EngineFinding{{
					Code: hub.CodeEngineArtifact, Path: diag.Path{diag.Field("bundle")},
					Message: "policy artifact " + ref + " cannot be fetched: this Node has no registry access",
				}}
				deterministic++
			case f.err != nil:
				code, coded := errcode.CodeOf(f.err)
				msg := "policy artifact " + ref + ": " + f.err.Error()
				if !coded || code != hub.CodeEngineArtifact {
					msg = "policy artifact " + ref + " is unavailable: " + f.err.Error()
					unavailable++
				} else {
					deterministic++
				}
				fs = []hub.EngineFinding{{
					Code: hub.CodeEngineArtifact, Path: diag.Path{diag.Field("bundle")}, Message: msg, SignatureFailed: hub.SignatureFailed(f.err),
				}}
			default:
				var err error
				if ce, fs, err = e.Artifact(ctx, r.Config, f.layers); err != nil {
					return nil, err
				}
				if len(fs) > 0 {
					deterministic++
				}
			}
			ds = append(ds, b.engineFindings(r, fs)...)
		}
		if ce == nil {
			continue
		}
		b.engines[n] = ce
		if total.Add(ce.Usage) && !over {
			if msg := total.Over(); msg != "" {
				over = true
				deterministic++
				ds = append(ds, b.engineFindings(r, []hub.EngineFinding{{Code: hub.CodeEngineLimit, Message: msg}})...)
			}
		}
	}
	b.engineUsage = total
	if len(ds) > 0 && unavailable > 0 && deterministic == 0 {
		return ds, ErrArtifactsUnavailable
	}
	return ds, nil
}

// engineFindings locates engine findings of the Policy r under its
// spec.config.
func (b *build) engineFindings(r *hub.Resource, fs []hub.EngineFinding) diag.List {
	ds := make(diag.List, 0, len(fs))
	for _, f := range fs {
		p := diag.Path{diag.Field("spec"), diag.Field("config")}.Append(f.Path...)
		ds = append(ds, diag.Diagnostic{
			Code: f.Code, Severity: diag.SeverityError, Location: b.loc.at(r, p), Resource: r.ResourceID(),
			Path: p, Message: f.Message, Hint: f.Hint, SignatureFailed: f.SignatureFailed,
		})
	}
	return ds
}
