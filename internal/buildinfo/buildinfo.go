// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package buildinfo reports the version, commit and build flavor that the
// release build embeds in every Ruralz binary. What a binary serves follows
// from its milestone (internal/milestone), not from these.
//
// The three package-level variables are the one exception to the rule
// against mutable package-level state: the linker sets them through
// -ldflags -X (see the Makefile), and nothing assigns them at run time.
package buildinfo

// Set by the linker: -X github.com/ravindu-rev/ruralz/internal/buildinfo.version=...
var (
	version = "0.0.0-dev"
	commit  = "unknown"
	flavor  = "default"
)

// Info is the build metadata of a binary.
type Info struct {
	// Version is the product SemVer without the leading "v".
	Version string
	// Commit is the full Git commit the binary was built from.
	Commit string
	// Flavor is the build flavor: "default", or "fips" from M5.
	Flavor string
}

// Get returns the build metadata of the running binary.
func Get() Info { return Info{Version: version, Commit: commit, Flavor: flavor} }
