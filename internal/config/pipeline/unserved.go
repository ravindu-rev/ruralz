// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Unserved returns an RZ-CFG-040 error for each use in b of what the build
// does not serve, sorted: a kind, a field, an enum value
// (registry.Registry.CheckFeatures) or a Policy type (CheckServed), in every
// resource, whether a Route reaches it or not. files locates the findings
// (Result.Files); nil locates each by its resource's own source.
//
// It is the serve check of a Node, which refuses a Revision with such a use
// once it has the digest. A Pipeline with Options.WarnUnserved reports the same
// findings as warnings, so ruralz says in advance what a Node of its release
// would refuse (docs/architecture/02-configuration-model.md "Diagnostics and
// source map").
func (p *Pipeline) Unserved(b *hub.Bundle, files *tree.FileTable) (diag.List, error) {
	var out diag.List
	for _, r := range b.Resources() {
		if r.Tree != nil {
			at := func(pos tree.Pos) diag.Location { return locate(files, r, pos) }
			ds, err := p.reg.CheckFeatures(p.hub, r.Kind, r.Name, r.Tree, at)
			if err != nil {
				return nil, err
			}
			out = append(out, ds...)
		}
		if pol, ok := hub.Object[v1alpha1.Policy](r); ok && pol != nil {
			if d, bad := p.reg.CheckServed(pol); bad {
				d.Location = locatePath(files, r, d.Path)
				out = append(out, d)
			}
		}
	}
	out.Sort()
	return out, nil
}

// warnUnserved is Unserved with warnings for errors.
func (p *Pipeline) warnUnserved(b *hub.Bundle, files *tree.FileTable) (diag.List, error) {
	ds, err := p.Unserved(b, files)
	for i := range ds {
		ds[i].Severity = diag.SeverityWarning
	}
	return ds, err
}
