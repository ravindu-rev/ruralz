// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// AnnotationTitle is the annotation that titles an artifact's layer.
const AnnotationTitle = "org.opencontainers.image.title"

// maxArtifactLayers bounds the layers of one artifact, so a manifest
// cannot make a pull fetch more blobs than an artifact can hold.
const maxArtifactLayers = 1024

// ErrArtifactLayout reports a manifest that is not an OCI artifact of the
// type a pull wants: its artifact type, config or a layer descriptor.
var ErrArtifactLayout = errors.New("signing: the manifest is not an artifact of the wanted type")

// ArtifactOptions configures PullArtifact.
type ArtifactOptions struct {
	// ArtifactType is the artifact type the manifest must carry.
	// Required.
	ArtifactType string
	// Code is the RZ code of every deterministic failure: a layout of
	// another kind, content that does not hash to its digest or passes
	// MaxBytes, and a signature that does not pass. Required.
	Code string
	// Verifier checks the manifest's signatures under the trust policy
	// that governs the artifact; nil, or one of mode off, checks none,
	// which is a degraded state of the caller's to raise. Under ModeWarn
	// a signature that does not pass is reported in
	// PulledArtifact.Unverified and the pull goes on.
	Verifier *SigstoreVerifier
	// MaxBytes bounds the layers' total size; zero or more than
	// MaxArtifactBytes means MaxArtifactBytes.
	MaxBytes int64
}

// ArtifactLayer is one layer of a pulled artifact.
type ArtifactLayer struct {
	// MediaType is the layer's media type.
	MediaType string
	// Title is its AnnotationTitle, "" without one.
	Title string
	// Digest is its digest, which Data hashes to.
	Digest revision.Digest
	// Data are its bytes.
	Data []byte
}

// PulledArtifact is an OCI artifact pulled and checked.
type PulledArtifact struct {
	// Manifest is the manifest pulled.
	Manifest Descriptor
	// Raw are the manifest's bytes, which hash to Manifest.Digest.
	Raw []byte
	// Layers are its layers in manifest order.
	Layers []ArtifactLayer
	// Signatures are the signatures that verified, none without a
	// Verifier.
	Signatures []Signature
	// Unverified is why the signatures did not pass under ModeWarn, nil
	// otherwise.
	Unverified error
}

// LayerDescriptor is one layer an artifact manifest lists.
type LayerDescriptor struct {
	Descriptor
	// Title is its AnnotationTitle, "" without one.
	Title string
}

// ParseArtifact reads manifest, an OCI artifact's manifest, and returns
// its layers: an OCI image manifest of artifact type want over the OCI
// empty config, of 1 to 1024 layers, each with a media type, a sha256
// digest and a positive size. Any other layout matches ErrArtifactLayout
// and carries no RZ code: the caller's kind of artifact decides it.
func ParseArtifact(manifest []byte, want string) ([]LayerDescriptor, error) {
	descs, err := artifactLayout(manifest, want)
	if err != nil {
		return nil, err
	}
	out := make([]LayerDescriptor, len(descs))
	for i, d := range descs {
		dg, _ := ParseDigest(d.Digest)
		out[i] = LayerDescriptor{Descriptor: Descriptor{MediaType: d.MediaType, Digest: dg, Size: d.Size}, Title: d.Annotations[AnnotationTitle]}
	}
	return out, nil
}

// artifactLayout is ParseArtifact over the JSON descriptors.
func artifactLayout(manifest []byte, want string) ([]ociDescriptor, error) {
	var m referrerManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("%w: not JSON: %w", ErrArtifactLayout, err)
	}
	switch {
	case m.SchemaVersion != 2 || m.MediaType != MediaTypeImageManifest:
		return nil, fmt.Errorf("%w: schema version %d and media type %q, want an OCI image manifest", ErrArtifactLayout, m.SchemaVersion, m.MediaType)
	case m.ArtifactType != want:
		return nil, fmt.Errorf("%w: artifact type %q, want %s", ErrArtifactLayout, m.ArtifactType, want)
	case m.Config.MediaType != MediaTypeEmpty:
		return nil, fmt.Errorf("%w: config media type %q, want the OCI empty config", ErrArtifactLayout, m.Config.MediaType)
	case len(m.Layers) == 0 || len(m.Layers) > maxArtifactLayers:
		return nil, fmt.Errorf("%w: %d layers, want 1 to %d", ErrArtifactLayout, len(m.Layers), maxArtifactLayers)
	}
	for i, l := range m.Layers {
		if l.MediaType == "" {
			return nil, fmt.Errorf("%w: layer %d has no media type", ErrArtifactLayout, i)
		}
		if _, err := ParseDigest(l.Digest); err != nil {
			return nil, fmt.Errorf("%w: layer %d digest: %w", ErrArtifactLayout, i, err)
		}
		if l.Size <= 0 {
			return nil, fmt.Errorf("%w: layer %d size %d", ErrArtifactLayout, i, l.Size)
		}
	}
	return m.Layers, nil
}

// PullArtifact pulls the OCI artifact whose manifest is m from repo,
// within FetchTimeout: the manifest, by digest, checked against the layout
// of o.ArtifactType; its signatures under o.Verifier; then each layer by
// digest, all within MaxBytes together. Nothing of the layers is read
// before the signature passes. A layout of another kind, content that does
// not hash to its digest or passes MaxBytes, and a signature that does not
// pass carry o.Code and are deterministic; a registry that cannot answer
// (ErrUnavailable, ErrDenied, ErrNotFound) or the time budget passing
// (ErrTimeout) carries none, so the caller retries.
func PullArtifact(ctx context.Context, repo *Repository, m Descriptor, o ArtifactOptions) (*PulledArtifact, error) {
	if o.ArtifactType == "" || o.Code == "" {
		return nil, errors.New("signing: PullArtifact needs an artifact type and a code")
	}
	limit := o.MaxBytes
	if limit <= 0 || limit > MaxArtifactBytes {
		limit = MaxArtifactBytes
	}
	if m.MediaType == "" {
		m.MediaType = MediaTypeImageManifest
	}
	deterministic := func(err error) error { return errcode.Wrap(o.Code, err) }
	var out *PulledArtifact
	err := repo.within(ctx, FetchTimeout, func(ctx context.Context) error {
		raw, err := repo.FetchManifest(ctx, m)
		if err != nil {
			if errors.Is(err, ErrMismatch) || errors.Is(err, ErrTooLarge) {
				return deterministic(err)
			}
			return err
		}
		descs, err := artifactLayout(raw, o.ArtifactType)
		if err != nil {
			return deterministic(err)
		}
		var total int64
		for _, d := range descs {
			total += d.Size
			if total > limit {
				return deterministic(fmt.Errorf("%w: the artifact's layers hold more than %d bytes", ErrTooLarge, limit))
			}
		}
		p := &PulledArtifact{Manifest: m, Raw: raw}
		if o.Verifier != nil && o.Verifier.Mode() != ModeOff {
			res, err := o.Verifier.VerifyReferrers(ctx, repo, m)
			switch {
			case err == nil:
				p.Signatures = res.Valid
			case errors.Is(err, ErrUnsigned) && o.Verifier.Mode() == ModeWarn:
				p.Unverified = err
			case errors.Is(err, ErrUnsigned):
				return deterministic(err)
			default:
				return err
			}
		}
		for i, d := range descs {
			dg, _ := ParseDigest(d.Digest)
			data, err := repo.FetchBlob(ctx, Descriptor{MediaType: d.MediaType, Digest: dg, Size: d.Size}, d.Size)
			if err != nil {
				if errors.Is(err, ErrMismatch) || errors.Is(err, ErrTooLarge) {
					return deterministic(fmt.Errorf("layer %s: %w", strconv.Itoa(i), err))
				}
				return err
			}
			p.Layers = append(p.Layers, ArtifactLayer{MediaType: d.MediaType, Title: d.Annotations[AnnotationTitle], Digest: dg, Data: data})
		}
		out = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
