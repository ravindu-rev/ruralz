// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The OCI policy artifact of authz.opa and authz.cedar
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas"):
// an OCI image manifest of artifact type ArtifactTypePolicy over the OCI
// empty config, with one layer per Rego module, Cedar policy file or JSON
// document, each titled by its org.opencontainers.image.title annotation.
const (
	// ArtifactTypePolicy is the artifact type of a policy artifact.
	ArtifactTypePolicy = "application/vnd.ruralz.policy.v1"
	// MediaTypeRego is the media type of a Rego module layer.
	MediaTypeRego = "application/vnd.ruralz.policy.rego.v1"
	// MediaTypeCedar is the media type of a Cedar policy file layer.
	MediaTypeCedar = "application/vnd.ruralz.policy.cedar.v1"
	// MediaTypePolicyData is the media type of a JSON document layer: OPA
	// data or Cedar entities.
	MediaTypePolicyData = "application/vnd.ruralz.policy.data.v1+json"
)

// Codes of the engine findings.
const (
	// CodeEngineLimit is RZ-CFG-046: a Policy over its engine's caps, or a
	// Revision's engines over the ceiling of compiled engine memory or
	// entities.
	CodeEngineLimit = "RZ-CFG-046"
	// CodeEngineCompile is RZ-CFG-053: a Rego module or Cedar policy that
	// fails to compile, inline or fetched.
	CodeEngineCompile = "RZ-CFG-053"
	// CodeEngineArtifact is RZ-CFG-054: a policy artifact that is
	// unavailable, mismatches its digest, fails signature verification or
	// is not a policy artifact of its engine.
	CodeEngineArtifact = "RZ-CFG-054"
)

// The Revision-wide engine ceiling (docs/adr/0019-expressions-
// authorization-comprehension-stop.md "Engine memory"): the distinct
// engines one Revision builds, identical engines counted once, estimate at
// most MaxEngineMemoryBytes of compiled memory and hold at most
// MaxEngineEntities Cedar entities (targets); more is RZ-CFG-046.
const (
	// MaxEngineMemoryBytes is the ceiling of compiled engine memory.
	MaxEngineMemoryBytes = 64 << 20
	// MaxEngineEntities is the ceiling of entities.
	MaxEngineEntities = 50_000
	// EngineMemoryFactor turns an engine's canonical bytes into its
	// estimated compiled memory (hypothesis).
	EngineMemoryFactor = 4
)

// PolicyLayer is one layer of an OCI policy artifact: its media type, its
// org.opencontainers.image.title and its bytes, already checked against its
// digest.
type PolicyLayer struct {
	// MediaType is the layer's media type.
	MediaType string
	// Title is its org.opencontainers.image.title annotation.
	Title string
	// Data are its bytes.
	Data []byte
}

// EngineUsage is what one compiled engine counts toward the Revision-wide
// ceiling.
type EngineUsage struct {
	// Key identifies the engine's content, so identical engines compile
	// once and count once: the digest of the canonical content of its
	// policies and data or entities.
	Key string
	// MemoryBytes is its estimated compiled memory: its canonical bytes
	// times EngineMemoryFactor.
	MemoryBytes int64
	// Entities counts its Cedar entities; 0 for OPA.
	Entities int
}

// EngineFinding is one finding of an engine about a Policy: its code, its
// path under the Policy's spec.config, nil for the config itself, and its
// message and hint.
type EngineFinding struct {
	// Code is the RZ code.
	Code string
	// Path is the field's path under spec.config.
	Path diag.Path
	// Message is one line naming what fails.
	Message string
	// Hint is optional.
	Hint string
	// SignatureFailed is set for a policy artifact whose signature does not
	// pass (SignatureFailed).
	SignatureFailed bool
}

// CompiledEngine is one Policy's engine compiled from its config's inline
// policy or from its fetched policy artifact: its usage, and the engine's
// own compiled form, which the Policy type's Filter builds on, so the Node
// compiles each engine once.
type CompiledEngine struct {
	// Usage counts toward the Revision-wide ceiling.
	Usage EngineUsage
	// Value is the engine's compiled form, read only by its Filter.
	Value any
}

// Engine is the offline side of a policy engine type, authz.opa or
// authz.cedar: what stage I, stage J, the online stage and the Node's
// activation ask of a Policy before its Filter is built
// (docs/architecture/02-configuration-model.md "Validation and diff
// semantics"). Each binary passes internal/filter/builtin/checks.Engines()
// to the pipeline, so internal/config never imports an engine. An Engine
// is safe for concurrent use.
type Engine interface {
	// ReadsRequestBody reports whether the inline policy of cfg can read
	// the request body, which places the Policy in onRequestBody. A config
	// naming a bundle declares it with readsBody instead, and an inline
	// policy that does not compile reads none: stage J reports it.
	ReadsRequestBody(cfg any) (bool, error)
	// Inline compiles the inline policy of cfg, with its data or entities,
	// under the Policy's caps: the compiled engine, nil with findings
	// (RZ-CFG-053, RZ-CFG-046) or for a config naming a bundle. ctx bounds
	// the work, and its end is its error.
	Inline(ctx context.Context, cfg any) (*CompiledEngine, []EngineFinding, error)
	// Artifact compiles the layers of the policy artifact cfg's bundle
	// names, under the Policy's caps: a layout that is not a policy
	// artifact of the engine is RZ-CFG-054, policies that fail to compile
	// or a body read readsBody does not declare RZ-CFG-053, and caps passed
	// RZ-CFG-046. ctx bounds the work, and its end is its error.
	Artifact(ctx context.Context, cfg any, layers []PolicyLayer) (*CompiledEngine, []EngineFinding, error)
}

// Engines maps authz.opa and authz.cedar to their Engine; a type without
// one is absent.
type Engines map[v1alpha1.PolicyType]Engine

// EngineBundle returns the bundle reference of cfg, a config of an engine
// type, and whether it names one: an authz.opa or authz.cedar config with
// bundle set. Any other config names none.
func EngineBundle(cfg any) (string, bool) {
	switch c := cfg.(type) {
	case *v1alpha1.AuthzOPAConfig:
		if c != nil && c.Bundle != "" {
			return c.Bundle, true
		}
	case *v1alpha1.AuthzCedarConfig:
		if c != nil && c.Bundle != "" {
			return c.Bundle, true
		}
	}
	return "", false
}

// PolicyArtifacts fetches OCI policy artifacts for the online stage: by
// digest, from the registry with the binary's credentials, verified under
// the Plugin trust policy, the manifest checked against the policy
// artifact layout and every layer against its digest. An error with
// CodeEngineArtifact is deterministic: a digest mismatch, a signature that
// does not pass (SignatureFailed) or a layout of another kind; any other error
// is the registry not answering within the fetch limits, which a Node retries.
// Implementations are safe for concurrent use.
type PolicyArtifacts interface {
	// Fetch returns the layers of the artifact ref names, in manifest
	// order.
	Fetch(ctx context.Context, ref string) ([]PolicyLayer, error)
}

// UsageTotal is the Revision-wide engine use: the distinct engines'
// estimated memory and entities, each engine counted once by its key.
type UsageTotal struct {
	MemoryBytes int64
	Entities    int
	seen        map[string]bool
}

// Add counts u unless an engine of its key was counted already, and
// reports whether it counted it.
func (t *UsageTotal) Add(u EngineUsage) bool {
	if t.seen == nil {
		t.seen = map[string]bool{}
	}
	if t.seen[u.Key] {
		return false
	}
	t.seen[u.Key] = true
	t.MemoryBytes += u.MemoryBytes
	t.Entities += u.Entities
	return true
}

// Over returns the message of the ceiling t passes, "" within it.
func (t *UsageTotal) Over() string {
	switch {
	case t.MemoryBytes > MaxEngineMemoryBytes:
		return fmt.Sprintf("the Revision's authz.opa and authz.cedar engines estimate %d bytes of compiled memory, more than the ceiling of %d",
			t.MemoryBytes, MaxEngineMemoryBytes)
	case t.Entities > MaxEngineEntities:
		return fmt.Sprintf("the Revision's authz.cedar engines hold %d entities, more than the ceiling of %d", t.Entities, MaxEngineEntities)
	default:
		return ""
	}
}
