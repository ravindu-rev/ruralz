// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Source is a branch Ruralz Control tracks: what the process configuration
// takes from it, and the state its last fetch left.
type Source struct {
	fleet.GitSource
	// Control reports that the branch's control/ defines the Environments
	// and Clusters, as git.url's does.
	Control bool
	// Bundles are the directories Environments build from, by name.
	Bundles []BoundBundle
}

// BoundBundle is a Bundle's directory and the Environments bound to it, by
// name: those a git.bundles[] entry lists, and for the default Bundle every
// applied one without an entry.
type BoundBundle struct {
	Directory    string   `json:"directory"`
	Environments []string `json:"environments"`
}

// Sources returns the tracked branches, that of git.url first.
func (c *Controller) Sources() ([]Source, error) {
	cfg := c.o.Config()
	names := map[string]bool{}
	for _, b := range cfg.Git.Bundles {
		for _, e := range b.Environments {
			names[e] = true
		}
	}
	states := map[string]fleet.GitSource{}
	if err := view(c.o.Store, func(v controlstore.View) error {
		all, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
		if err != nil {
			return err
		}
		for _, e := range all {
			names[e.Name] = true
		}
		found, err := fleet.GitSources(v)
		for _, s := range found {
			states[fleet.GitSourceKey(s.URL, s.Branch)] = s
		}
		return err
	}); err != nil {
		return nil, err
	}
	type bundle struct {
		config.Repository
		directory string
	}
	bound := map[bundle][]string{}
	for _, e := range slices.Sorted(maps.Keys(names)) {
		if r, directory, ok := cfg.BundleOf(e); ok {
			bound[bundle{r, directory}] = append(bound[bundle{r, directory}], e)
		}
	}
	var out []Source
	for _, r := range cfg.Repositories() {
		s := Source{GitSource: states[fleet.GitSourceKey(r.URL, r.Branch)], Control: r == cfg.Git.Repository, Bundles: []BoundBundle{}}
		s.URL, s.Branch = r.URL, r.Branch
		for b, environments := range bound {
			if b.Repository == r {
				s.Bundles = append(s.Bundles, BoundBundle{b.directory, environments})
			}
		}
		slices.SortFunc(s.Bundles, func(a, b BoundBundle) int { return strings.Compare(a.Directory, b.Directory) })
		out = append(out, s)
	}
	return out, nil
}
