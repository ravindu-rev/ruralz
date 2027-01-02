// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"maps"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// Release is a product version that raised a schema level or first served an
// apiVersion.
type Release struct {
	Version controlstore.Version
	// Levels are the schema levels of every apiVersion it serves.
	Levels map[string]int
}

// releases lists, oldest first, the versions of Ruralz Control that raised a
// schema level or first served an apiVersion, each with the level of every
// apiVersion it serves (docs/architecture/02-configuration-model.md "Version
// skew"). A release that does either adds its row, and no other line: what
// the row leaves out, no source is built from under its version.
func releases() []Release {
	return []Release{
		{Version: controlstore.Version{Major: 0, Minor: 2}, Levels: map[string]int{v1alpha1.APIVersion: 1}},
		{Version: controlstore.Version{Major: 0, Minor: 3}, Levels: map[string]int{v1alpha1.APIVersion: 2}},
		{Version: controlstore.Version{Major: 0, Minor: 4}, Levels: map[string]int{v1alpha1.APIVersion: 3}},
		{Version: controlstore.Version{Major: 0, Minor: 5}, Levels: map[string]int{v1alpha1.APIVersion: 3, v1beta1.APIVersion: 0}},
		{Version: controlstore.Version{Major: 0, Minor: 6}, Levels: map[string]int{v1alpha1.APIVersion: 4, v1beta1.APIVersion: 1}},
	}
}

// levelsOf returns the schema level per apiVersion Revisions render at under
// a Control Store version, whichever binary leads: a replica of the next
// release renders at the version's levels, and reads the apiVersions the
// version serves alone, until the upgrade is finalized
// (docs/engineering/04-release-versioning-and-compatibility.md "Ruralz
// Control upgrades"). A Control Store a development build began has no
// release's version and renders at own, the binary's own levels.
func levelsOf(rows []Release, v controlstore.Version, own map[string]int) map[string]int {
	if v.IsZero() {
		return maps.Clone(own)
	}
	out := map[string]int{v1alpha1.APIVersion: 0}
	for _, r := range rows {
		if v.Compare(r.Version) >= 0 {
			out = maps.Clone(r.Levels)
		}
	}
	return out
}
