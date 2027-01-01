// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Plugin artifact (docs/architecture/05-wasm-plugin-system.md "OCI
// artifact"): an OCI image manifest of artifact type ArtifactTypePlugin
// over a config of MediaTypePluginConfig, the artifact config message
// ArtifactConfig in its JSON encoding, with one layer of MediaTypeWasm,
// the guest binary.
const (
	// ArtifactTypePlugin is the artifact type of a Plugin's manifest.
	ArtifactTypePlugin = "application/vnd.ruralz.plugin.v1"
	// MediaTypePluginConfig is the media type of its config.
	MediaTypePluginConfig = "application/vnd.ruralz.plugin.config.v1+json"
	// MediaTypeWasm is the media type of its one layer.
	MediaTypeWasm = "application/wasm"
	// MaxPluginBytes is the artifact size limit, the guest binary's
	// (target): a larger layer is RZ-CFG-048 before it is fetched.
	MaxPluginBytes = 32 << 20
)

// Codes of the Plugin artifact checks
// (docs/architecture/05-wasm-plugin-system.md "Failure semantics and the
// RZ-PLG registry").
const (
	// CodePluginArtifact is RZ-CFG-028: an artifact unavailable, of
	// another digest or layout, or disagreeing with its Plugin.spec.
	CodePluginArtifact = "RZ-CFG-028"
	// CodePluginSignature is RZ-CFG-033: a Plugin signature that does not
	// pass the Plugin trust policy.
	CodePluginSignature = "RZ-CFG-033"
	// CodePluginStructure is RZ-CFG-048: an artifact past the size and
	// structure limits.
	CodePluginStructure = "RZ-CFG-048"
)

// SignatureFailed reports whether err is of an artifact whose signature does
// not pass the Plugin trust policy. A policy artifact and a pinned image fail
// with a code of their own, which wraps CodePluginSignature.
func SignatureFailed(err error) bool { return errcode.Has(err, CodePluginSignature) }

// PluginArtifacts fetches Plugin artifacts for the online stage: by the
// @sha256 digest of Plugin.spec.image, from the registry the reference
// names with the binary's credentials, verified under the Plugin trust
// policy. An error with CodePluginArtifact, CodePluginSignature or
// CodePluginStructure is deterministic; any other is the registry not
// answering within the fetch limits. Implementations are safe for
// concurrent use.
type PluginArtifacts interface {
	// Fetch returns the guest binary of the artifact image names.
	Fetch(ctx context.Context, image string) ([]byte, error)
}

// PluginChecker checks fetched Plugin artifacts for the online stage the
// way a Node activates them (docs/architecture/05-wasm-plugin-system.md
// "Failure semantics and the RZ-PLG registry"): each binary against its
// Plugin.spec, compiled and instantiated, each config run through
// rz_configure, and the Revision's accounted compiled code against the
// Node limit. internal/pluginhost implements it; the binaries that run the
// online stage pass it.
type PluginChecker interface {
	// Check checks plugins, each with its fetched binary, and returns the
	// findings in input order, the Revision-wide ones last.
	Check(ctx context.Context, plugins []PluginCheck) ([]PluginFinding, error)
}

// PluginCheck is one Plugin of the online stage with its fetched binary.
type PluginCheck struct {
	// Name is the Plugin's name and Spec its spec.
	Name string
	Spec *v1alpha1.PluginSpec
	// Binary is the guest binary its artifact holds.
	Binary []byte
	// Configs are the configs rz_configure receives, one per plugin
	// Policy some effective chain runs that names the Plugin, in
	// canonical order.
	Configs []PluginConfigCheck
}

// PluginConfigCheck is one plugin Policy's config for rz_configure.
type PluginConfigCheck struct {
	// Policy is the plugin Policy's name.
	Policy string
	// Config is its config; a configSchema key field still holds its
	// {secretRef: ...}, for which the checker configures a throwaway key
	// of the declared algorithm.
	Config map[string]any
}

// PluginFinding is one finding of a PluginChecker.
type PluginFinding struct {
	// Plugin names the Plugin the finding is about; Policy, when set, the
	// plugin Policy whose config it concerns.
	Plugin, Policy string
	// Code is its RZ-CFG code.
	Code string
	// Severity is SeverityWarning for a finding that refuses nothing; any other,
	// the zero value included, is an error.
	Severity diag.Severity
	// Path is where under the resource it applies: under spec.config for
	// a Policy, under spec for a Plugin.
	Path diag.Path
	// Message is one line of operator-facing text; Hint is optional.
	Message, Hint string
}
