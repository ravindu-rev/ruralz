// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes of content pinned by digest
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
// Content that breaks a rule of its field keeps the code of that rule.
const (
	// CodePinnedLimit is RZ-CFG-001: content that passes what the source
	// limit leaves for it.
	CodePinnedLimit = "RZ-CFG-001"
	// CodePinnedDigest is RZ-CFG-027: content that does not hash to its
	// pin.
	CodePinnedDigest = "RZ-CFG-027"
	// CodePinnedContent is RZ-CFG-063: content that is unavailable or
	// cannot be verified.
	CodePinnedContent = "RZ-CFG-063"
)

// PinnedField names a field that pins content by digest.
type PinnedField uint8

// The fields that pin content.
const (
	// PinnedDescriptors is Upstream.spec.grpc.descriptors: a binary
	// protobuf FileDescriptorSet.
	PinnedDescriptors PinnedField = iota + 1
	// PinnedSupergraph is Route.spec.graphql.supergraph: a supergraph SDL.
	PinnedSupergraph
	// PinnedTrustedDocuments is config.trustedDocuments of
	// validation.graphql: a JSON map of GraphQL documents.
	PinnedTrustedDocuments
)

// PinnedFields returns every field that pins content.
func PinnedFields() []PinnedField {
	return []PinnedField{PinnedDescriptors, PinnedSupergraph, PinnedTrustedDocuments}
}

// Site returns the kind of the resources that hold f, and its path in them.
func (f PinnedField) Site() (v1alpha1.Kind, diag.Path) {
	switch f {
	case PinnedDescriptors:
		return v1alpha1.KindUpstream, diag.Path{diag.Field("spec"), diag.Field("grpc"), diag.Field("descriptors")}
	case PinnedSupergraph:
		return v1alpha1.KindRoute, diag.Path{diag.Field("spec"), diag.Field("graphql"), diag.Field("supergraph")}
	case PinnedTrustedDocuments:
		return v1alpha1.KindPolicy, diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("trustedDocuments")}
	default:
		return "", nil
	}
}

// String returns the field as a message names it.
func (f PinnedField) String() string {
	switch f {
	case PinnedDescriptors:
		return "grpc.descriptors"
	case PinnedSupergraph:
		return "graphql.supergraph"
	case PinnedTrustedDocuments:
		return "trustedDocuments"
	default:
		return "unknown field"
	}
}

// Pin is a field of a resource that pins content.
type Pin struct {
	// Resource holds the pin, at Path.
	Resource *Resource
	Path     diag.Path
	// Field is the field, and Content its value.
	Field   PinnedField
	Content *v1alpha1.PinnedContent
}

// Image returns the reference of an image pin, "" for a file.
func (p Pin) Image() string { return p.Content.Image }

// File returns the path and the digest of a file pin; false for an image,
// and for a digest that stage F refuses.
func (p Pin) File() (file string, d revision.Digest, ok bool) {
	if p.Content.Image != "" {
		return "", revision.Digest{}, false
	}
	d, err := revision.Parse(p.Content.Digest)
	return p.Content.File, d, err == nil
}

// Pins returns every pin of b in canonical order of their resources, each of
// which holds at most one.
func (b *Bundle) Pins() []Pin {
	var out []Pin
	for _, r := range b.resources {
		var (
			f PinnedField
			c *v1alpha1.PinnedContent
		)
		switch o := r.Object.(type) {
		case *v1alpha1.Upstream:
			if o != nil && o.Spec.GRPC != nil {
				f, c = PinnedDescriptors, o.Spec.GRPC.Descriptors
			}
		case *v1alpha1.Route:
			if o != nil && o.Spec.GraphQL != nil {
				f, c = PinnedSupergraph, o.Spec.GraphQL.Supergraph
			}
		case *v1alpha1.Policy:
			if cfg, ok := r.Config.(*v1alpha1.ValidationGraphQLConfig); ok && cfg != nil {
				f, c = PinnedTrustedDocuments, cfg.TrustedDocuments
			}
		default:
		}
		if c != nil {
			_, at := f.Site()
			out = append(out, Pin{Resource: r, Path: at, Field: f, Content: c})
		}
	}
	return out
}

// PinnedName names the content that c pins: a file by its digest, an image
// by its reference without the tag, which is informational. Pins of one name
// have the same content.
func PinnedName(c *v1alpha1.PinnedContent) string {
	if c == nil {
		return ""
	}
	if c.Image == "" {
		return c.Digest
	}
	name, digest, ok := strings.Cut(c.Image, "@")
	if !ok {
		return c.Image
	}
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name = name[:i]
	}
	return name + "@" + digest
}

// PinnedHook reads the content of one field: data holds the bytes, already
// checked against their pin. It returns the value the content has for the
// rest of the release, such as a parsed supergraph, which Bundle.PinnedValue
// hands to stages H and I, to the Filters and to the Node's snapshot
// compiler, and its findings: an error among them leaves the pin without a
// value. It checks the content by itself: a rule that holds the content
// against resources of the Bundle belongs to stage H or I, which read the
// value and run again once an image is there. The error is ctx's or a fault
// of the release. A hook keeps data only within its value, never changes it,
// and is safe for concurrent use.
//
// The pipeline calls it once per content and field: for a file at stage H,
// before the rules of the stage, wherever the file comes from, and for an
// image at the online stage and at a Node's activation. It does not call it
// for content whose value another Bundle of the process still holds
// (PinnedValues).
type PinnedHook func(ctx context.Context, data []byte) (value any, findings []PinnedFinding, err error)

// PinnedHooks maps a field to its hook. The content of a field without one
// is read and verified, and has no value. Each binary passes
// internal/filter/builtin/checks.Pinned() to the pipeline, so
// internal/config imports no parser.
type PinnedHooks map[PinnedField]PinnedHook

// PinnedFinding is one finding of a hook, reported at the pin's field of
// every resource that pins the content there.
type PinnedFinding struct {
	// Code is the RZ code of the rule the content breaks.
	Code string
	// Message is one line of operator-facing text. A finding with a
	// position ends with "at L:C", the line and column within the content.
	Message string
	// Hint is optional.
	Hint string
}

// PinnedImages fetches the content of pinned images: by digest, from the
// registry the reference names with the binary's credentials, verified under
// the Plugin trust policy. An error with CodePinnedLimit, CodePinnedDigest or
// CodePinnedContent is lasting: more content than the caller takes, a digest
// mismatch, another layout, a signature that does not pass (SignatureFailed) or
// a registry that may not be asked. Any other is the registry not answering
// within the fetch limits, which a Node retries. Implementations are safe for
// concurrent use.
type PinnedImages interface {
	// Fetch returns the content of the image a pin names. More than limit
	// bytes are CodePinnedLimit, told before any of them is fetched.
	Fetch(ctx context.Context, image string, limit int64) ([]byte, error)
}

// PinnedFile is the verified content of the files that a Revision pins by
// one digest, which travels beside the canonical bytes.
type PinnedFile struct {
	Digest revision.Digest
	// Path is the first path, in byte order, that the Bundle pins it at.
	Path string
	Data []byte
}

// PinnedPaths returns every path at which the Bundle of v pins a file, each
// once and in path order, with the verified content: what a load of the
// rendered Bundle finds beside it
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
func (v *Validated) PinnedPaths() []PinnedFile {
	data := make(map[revision.Digest][]byte, len(v.PinnedFiles))
	for _, f := range v.PinnedFiles {
		data[f.Digest] = f.Data
	}
	var out []PinnedFile
	for _, p := range v.Bundle.Pins() {
		if file, d, ok := p.File(); ok {
			out = append(out, PinnedFile{Digest: d, Path: file, Data: data[d]})
		}
	}
	slices.SortFunc(out, func(a, b PinnedFile) int { return strings.Compare(a.Path, b.Path) })
	return slices.CompactFunc(out, func(a, b PinnedFile) bool { return a.Path == b.Path })
}

// PinnedKey names the content of one field.
type PinnedKey struct {
	Field PinnedField
	// Name is the content's PinnedName.
	Name string
}

// pinnedValue is what a hook made of some content. The Bundles that share the
// value share this one, so that it is gone when the last of them is.
type pinnedValue struct{ value any }

// WithPinned returns a Bundle of b's resources in which values, what the
// hooks made of pinned content, join those b has already. b is not changed.
func (b *Bundle) WithPinned(values map[PinnedKey]any) *Bundle {
	boxes := make(map[PinnedKey]*pinnedValue, len(values))
	for key, value := range values {
		boxes[key] = &pinnedValue{value}
	}
	return b.withPinned(boxes)
}

// withPinned is WithPinned for values that other Bundles may have too.
func (b *Bundle) withPinned(values map[PinnedKey]*pinnedValue) *Bundle {
	out := *b
	out.pinned = maps.Clone(b.pinned)
	if out.pinned == nil {
		out.pinned = make(map[PinnedKey]*pinnedValue, len(values))
	}
	maps.Copy(out.pinned, values)
	return &out
}

// PinnedValue returns what the hook of f made of the content that c pins in
// a resource of b. ok is false when the content is not at hand, as that of
// an image is not before the online stage, when a finding leaves it without
// a value, and when f has no hook.
func (b *Bundle) PinnedValue(f PinnedField, c *v1alpha1.PinnedContent) (value any, ok bool) {
	if c == nil {
		return nil, false
	}
	v, ok := b.pinned[PinnedKey{Field: f, Name: PinnedName(c)}]
	if !ok {
		return nil, false
	}
	return v.value, true
}

// PinnedValues finds what the hooks of a process made of pinned content for as
// long as some Bundle holds it. To read a large supergraph takes seconds and
// much memory, so a new Revision that pins the content of the active one gets
// the value that is there. It holds nothing itself: with the last Bundle that
// has a value the value goes too. The zero PinnedValues is ready for use, by
// several goroutines at once.
type PinnedValues struct {
	mu     sync.Mutex
	values map[PinnedKey]weak.Pointer[pinnedValue]
}

// Get returns the value under key that some Bundle of Hold has.
func (p *PinnedValues) Get(key PinnedKey) (value any, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v := p.values[key].Value(); v != nil {
		return v.value, true
	}
	return nil, false
}

// Hold returns b.WithPinned(values), and from then on Get finds the values
// while that Bundle is in use, or another one made from it. Where Get finds a
// value for a key already, which a run beside this one made, the Bundle has
// that one.
func (p *PinnedValues) Hold(b *Bundle, values map[PinnedKey]any) *Bundle {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.values, func(_ PinnedKey, v weak.Pointer[pinnedValue]) bool { return v.Value() == nil })
	boxes := make(map[PinnedKey]*pinnedValue, len(values))
	for key, value := range values {
		box := p.values[key].Value()
		if box == nil {
			box = &pinnedValue{value}
			if p.values == nil {
				p.values = map[PinnedKey]weak.Pointer[pinnedValue]{}
			}
			p.values[key] = weak.Make(box)
		}
		boxes[key] = box
	}
	return b.withPinned(boxes)
}
