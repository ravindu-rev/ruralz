// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"encoding/json"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// MediaTypeImageIndex is the OCI image index: the form of a referrers
// answer.
const MediaTypeImageIndex = "application/vnd.oci.image.index.v1+json"

// ManifestContent is what a manifest says of itself, for a registry that
// serves it to clients that check it.
type ManifestContent struct {
	// MediaType is the manifest's own media type, MediaTypeImageManifest
	// when it names none.
	MediaType string
	// Blobs are the blobs an image manifest names, its config then its
	// layers, each digest once; none for a manifest of another media type.
	Blobs []Descriptor
}

// ParseManifest reads a manifest without wanting a layout of it, which is
// its client's check (ParseArtifact). A manifest that is not a JSON object,
// names a blob without a sha256 digest or a size, or names more than 1024
// layers is ErrArtifactLayout.
func ParseManifest(raw []byte) (ManifestContent, error) {
	var m referrerManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return ManifestContent{}, fmt.Errorf("%w: not JSON: %w", ErrArtifactLayout, err)
	}
	out := ManifestContent{MediaType: m.MediaType}
	if out.MediaType == "" {
		out.MediaType = MediaTypeImageManifest
	}
	if out.MediaType != MediaTypeImageManifest {
		return out, nil
	}
	if len(m.Layers) > maxArtifactLayers {
		return ManifestContent{}, fmt.Errorf("%w: %d layers, more than %d", ErrArtifactLayout, len(m.Layers), maxArtifactLayers)
	}
	seen := make(map[revision.Digest]bool, len(m.Layers)+1)
	for i, d := range append([]ociDescriptor{m.Config}, m.Layers...) {
		desc, err := d.descriptor()
		if err != nil {
			return ManifestContent{}, fmt.Errorf("%w: blob %d: %w", ErrArtifactLayout, i, err)
		}
		if !seen[desc.Digest] {
			seen[desc.Digest] = true
			out.Blobs = append(out.Blobs, desc)
		}
	}
	return out, nil
}

// descriptor converts d, refusing a digest that is not a full sha256 and a
// negative size.
func (d ociDescriptor) descriptor() (Descriptor, error) {
	dg, err := ParseDigest(d.Digest)
	if err != nil {
		return Descriptor{}, err
	}
	if d.Size < 0 {
		return Descriptor{}, fmt.Errorf("signing: descriptor size %d", d.Size)
	}
	return Descriptor{MediaType: d.MediaType, Digest: dg, Size: d.Size, ArtifactType: d.ArtifactType, Annotations: d.Annotations}, nil
}

// referrersIndex is the JSON of a referrers answer, an OCI image index.
type referrersIndex struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Manifests     []ociDescriptor `json:"manifests"`
}

// EncodeReferrers returns the answer of the OCI referrers API that lists
// referrers: an image index, empty for none.
func EncodeReferrers(referrers []Descriptor) ([]byte, error) {
	ix := referrersIndex{SchemaVersion: 2, MediaType: MediaTypeImageIndex, Manifests: make([]ociDescriptor, 0, len(referrers))}
	for _, d := range referrers {
		ix.Manifests = append(ix.Manifests, jsonDescriptor(d))
	}
	b, err := json.Marshal(ix)
	if err != nil {
		return nil, fmt.Errorf("signing: encode the referrers: %w", err)
	}
	return b, nil
}

// ParseReferrers reads what EncodeReferrers wrote.
func ParseReferrers(raw []byte) ([]Descriptor, error) {
	var ix referrersIndex
	if err := json.Unmarshal(raw, &ix); err != nil {
		return nil, fmt.Errorf("%w: not JSON: %w", ErrInvalidManifest, err)
	}
	if ix.SchemaVersion != 2 || ix.MediaType != MediaTypeImageIndex {
		return nil, fmt.Errorf("%w: schema version %d and media type %q, want an OCI image index", ErrInvalidManifest, ix.SchemaVersion, ix.MediaType)
	}
	out := make([]Descriptor, 0, len(ix.Manifests))
	for i, d := range ix.Manifests {
		desc, err := d.descriptor()
		if err != nil {
			return nil, fmt.Errorf("%w: referrer %d: %w", ErrInvalidManifest, i, err)
		}
		out = append(out, desc)
	}
	return out, nil
}
