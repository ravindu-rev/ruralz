// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"cmp"
	"context"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeArtifact is RZ-CFG-028: a Plugin artifact unavailable, of another
// digest or layout, or disagreeing with its Plugin.spec.
const CodeArtifact = "RZ-CFG-028"

// Online is the online stage, which follows the digest and never changes
// it (docs/architecture/02-configuration-model.md "Validation and diff
// semantics"). It fetches every image that the Bundle pins, verified under
// the Plugin trust policy, and runs on its content the checks stages H, I and
// K run on a pinned file (FetchPinned), the warnings about the calls that a
// mirror misses included (missedCalls). It fetches the artifact of every
// Plugin by the digest of its image, verified under the Plugin trust policy,
// and checks it as a Node activates it (onlinePlugins); and it fetches the
// policy artifact of each authz.opa and authz.cedar Policy some effective
// chain runs by digest, verified under the same trust policy, and compiles
// it, checking the Revision-wide engine ceiling (onlineEngines; RZ-CFG-046,
// RZ-CFG-053, RZ-CFG-054). ruralz bundle build runs it unless --offline is
// set and ruralz bundle validate only with --online (Request.Online); a Node
// fetches, verifies and compiles at activation instead. The error is ctx's or
// a fault of the binary.
func (p *Pipeline) Online(ctx context.Context, v *hub.Validated) (diag.List, error) {
	ds, _, err := p.online(ctx, v, nil, nil)
	return ds, err
}

// online is Online with the file table of the run and the bytes of its files,
// which locate the findings about pinned images, and with how many findings
// are of images whose registry did not answer when no other finding is about
// one.
func (p *Pipeline) online(ctx context.Context, v *hub.Validated, files *tree.FileTable, text func(tree.FileID) ([]byte, bool)) (ds diag.List, unanswered int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if v == nil || v.Bundle == nil {
		return nil, 0, nil
	}
	offline := v.Bundle
	ids, passing, err := p.fetchPinned(ctx, v, p.pinnedImages, files, text)
	if err != nil {
		return nil, 0, err
	}
	if passing {
		unanswered = len(ids)
	}
	mds := missedCalls(v.Bundle, offline, files)
	pds, err := p.onlinePlugins(ctx, v)
	if err != nil {
		return nil, 0, err
	}
	eds, err := p.onlineEngines(ctx, v)
	if err != nil {
		return nil, 0, err
	}
	return slices.Concat(ids, mds, pds, eds), unanswered, nil
}

// onlinePlugins is the online stage's Plugin half. Every Plugin of v, in
// canonical order, is fetched through Options.PluginArtifacts, at most
// Workers at once: a failure is the code it carries, RZ-CFG-028 for an
// unavailable artifact, a digest or layout mismatch, RZ-CFG-033 for a
// signature and RZ-CFG-048 for a binary past the size limit, at the
// Plugin's spec.image. The fetched ones then go to Options.Plugins with
// the configs of the plugin Policies naming them that some effective
// chain runs, which rz_configure receives as on a Node; its findings land
// on the Plugin, or on the Policy whose config they concern. A run
// without PluginArtifacts or Plugins fails every Plugin with RZ-CFG-028.
func (p *Pipeline) onlinePlugins(ctx context.Context, v *hub.Validated) (diag.List, error) {
	var plugins []*hub.Resource
	for _, r := range v.Bundle.Resources() {
		if r.Kind == v1alpha1.KindPlugin {
			plugins = append(plugins, r)
		}
	}
	if len(plugins) == 0 {
		return nil, nil
	}
	image := diag.Path{diag.Field("spec"), diag.Field("image")}
	var ds diag.List
	if p.pluginArts == nil || p.plugins == nil {
		for _, r := range plugins {
			ds = append(ds, diag.Diagnostic{
				Code: CodeArtifact, Severity: diag.SeverityError, Location: locatePath(nil, r, image), Resource: r.ResourceID(),
				Path: image, Message: "Plugin " + strconv.Quote(r.Name) + " cannot be fetched: this run has no registry access",
			})
		}
		return ds, nil
	}
	type fetched struct {
		bin []byte
		err error
	}
	got := make([]fetched, len(plugins))
	if err := p.parallel(ctx, len(plugins), func(_ *worker, i int) {
		pl, _ := hub.Object[v1alpha1.Plugin](plugins[i])
		if pl != nil {
			got[i].bin, got[i].err = p.pluginArts.Fetch(ctx, pl.Spec.Image)
		}
	}); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	runs := attachmentsOf(v.Bundle, v.Chains, nil)
	configs := map[string][]hub.PluginConfigCheck{}
	for _, r := range v.Bundle.Resources() {
		pol, ok := hub.Object[v1alpha1.Policy](r)
		if !ok || pol == nil || pol.Spec.Type != v1alpha1.PolicyTypePlugin || len(runs[pol.Metadata.Name]) == 0 {
			continue
		}
		cfg := map[string]any{}
		if c, ok := r.Config.(*v1alpha1.PluginConfig); ok && c != nil {
			cfg = map[string]any(*c)
		}
		configs[pol.Spec.Plugin] = append(configs[pol.Spec.Plugin], hub.PluginConfigCheck{Policy: pol.Metadata.Name, Config: cfg})
	}
	var checks []hub.PluginCheck
	byName := map[string]*hub.Resource{}
	for i, r := range plugins {
		pl, _ := hub.Object[v1alpha1.Plugin](r)
		if pl == nil {
			continue
		}
		byName[r.Name] = r
		if err := got[i].err; err != nil {
			code, ok := errcode.CodeOf(err)
			if !ok {
				code = CodeArtifact
			}
			ds = append(ds, diag.Diagnostic{
				Code: code, Severity: diag.SeverityError, Location: locatePath(nil, r, image), Resource: r.ResourceID(),
				Path: image, Message: "Plugin " + strconv.Quote(r.Name) + " artifact " + pl.Spec.Image + ": " + err.Error(),
				SignatureFailed: hub.SignatureFailed(err),
			})
			continue
		}
		checks = append(checks, hub.PluginCheck{Name: r.Name, Spec: &pl.Spec, Binary: got[i].bin, Configs: configs[r.Name]})
	}
	if len(checks) == 0 {
		return ds, nil
	}
	findings, err := p.plugins.Check(ctx, checks)
	if err != nil {
		return nil, err
	}
	for _, f := range findings {
		r := byName[f.Plugin]
		if f.Policy != "" {
			pr, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: f.Policy})
			if !ok {
				continue
			}
			r = pr
		}
		if r == nil {
			continue
		}
		ds = append(ds, diag.Diagnostic{
			Code: f.Code, Severity: cmp.Or(f.Severity, diag.SeverityError), Location: locatePath(nil, r, f.Path), Resource: r.ResourceID(),
			Path: f.Path, Message: f.Message, Hint: f.Hint,
		})
	}
	return ds, nil
}
