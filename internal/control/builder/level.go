// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"maps"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// release is a product version that raised a schema level or first served
// an apiVersion.
type release struct {
	version controlstore.Version
	levels  map[string]int
}

// releases lists, oldest first, the versions of Ruralz Control that raised a
// schema level or first served an apiVersion, each with the level of every
// apiVersion it serves (docs/architecture/02-configuration-model.md "Version
// skew"). A release that does either adds its row, and no other line: what
// the row leaves out, no source is built from under its version.
func releases() []release {
	return []release{
		{version: controlstore.Version{Major: 0, Minor: 2}, levels: map[string]int{v1alpha1.APIVersion: 1}},
		{version: controlstore.Version{Major: 0, Minor: 3}, levels: map[string]int{v1alpha1.APIVersion: 2}},
	}
}

// levelsOf returns the schema level per apiVersion Revisions render at under
// a Control Store version, whichever binary leads: a replica of the next
// release renders at the version's levels, and reads the apiVersions the
// version serves alone, until the upgrade is finalized
// (docs/engineering/04-release-versioning-and-compatibility.md "Ruralz
// Control upgrades"). A Control Store a development build began has no
// release's version and renders at own, the binary's own levels.
func levelsOf(rows []release, v controlstore.Version, own map[string]int) map[string]int {
	if v.IsZero() {
		return maps.Clone(own)
	}
	out := map[string]int{v1alpha1.APIVersion: 0}
	for _, r := range rows {
		if v.Compare(r.version) >= 0 {
			out = maps.Clone(r.levels)
		}
	}
	return out
}
