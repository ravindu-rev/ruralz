// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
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

// ArtifactLayout is the manifest layout of one kind of OCI artifact.
type ArtifactLayout struct {
	// AnyType admits an OCI image manifest of every artifact type and
	// config, whose layers may be empty: the image that holds content pinned
	// by digest is one. ArtifactType and ConfigMediaType are then not read.
	AnyType bool
	// ArtifactType is the artifact type the manifest must carry.
	// Required.
	ArtifactType string
	// ConfigMediaType is the media type the config must have, its digest
	// a sha256 one and its size positive; "" wants the OCI empty config.
	ConfigMediaType string
	// LayerMediaType is the media type every layer must have; "" admits
	// any.
	LayerMediaType string
	// Layers is the layer count; 0 admits 1 to 1024.
	Layers int
}

// ArtifactOptions configures PullArtifact.
type ArtifactOptions struct {
	// ArtifactLayout is the layout the manifest must have. Required.
	ArtifactLayout
	// Code is the RZ code of every deterministic failure SignatureCode and
	// SizeCode leave to it: a layout of another kind, content that does
	// not hash to its digest, layers past MaxBytes and a signature that
	// does not pass. Required.
	Code string
	// SignatureCode is the RZ code of a signature that does not pass; ""
	// uses Code.
	SignatureCode string
	// SizeCode is the RZ code of layers that hold more than MaxBytes
	// together, as their descriptors state; "" uses Code.
	SizeCode string
	// DigestCode is the RZ code of content that does not hash to its digest;
	// "" uses Code.
	DigestCode string
	// Verifier checks the manifest's signatures under the trust policy
	// that governs the artifact; nil, or one of mode off, checks none,
	// which is a degraded state of the caller's to raise. Under ModeWarn
	// a signature that does not pass is reported in
	// PulledArtifact.Unverified and the pull goes on.
	Verifier *SigstoreVerifier
	// MaxBytes bounds the layers' total size: zero or more than
	// MaxArtifactBytes means MaxArtifactBytes, and a negative one admits only
	// empty layers.
	MaxBytes int64
}

// limit returns the bytes that the layers may hold together.
func (o *ArtifactOptions) limit() int64 {
	switch {
	case o.MaxBytes < 0:
		return 0
	case o.MaxBytes == 0:
		return MaxArtifactBytes
	default:
		return min(o.MaxBytes, MaxArtifactBytes)
	}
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
// its layers: an OCI image manifest of l's artifact type over l's config,
// with l's layers, each with a media type, l's when it names one, a sha256
// digest and a positive size. Any other layout matches ErrArtifactLayout
// and carries no RZ code: the caller's kind of artifact decides it.
func ParseArtifact(manifest []byte, l ArtifactLayout) ([]LayerDescriptor, error) {
	descs, err := artifactLayout(manifest, l)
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
func artifactLayout(manifest []byte, want ArtifactLayout) ([]ociDescriptor, error) {
	var m referrerManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("%w: not JSON: %w", ErrArtifactLayout, err)
	}
	switch {
	case m.SchemaVersion != 2 || m.MediaType != MediaTypeImageManifest:
		return nil, fmt.Errorf("%w: schema version %d and media type %q, want an OCI image manifest", ErrArtifactLayout, m.SchemaVersion, m.MediaType)
	case !want.AnyType && m.ArtifactType != want.ArtifactType:
		return nil, fmt.Errorf("%w: artifact type %q, want %s", ErrArtifactLayout, m.ArtifactType, want.ArtifactType)
	case !want.AnyType && want.ConfigMediaType == "" && m.Config.MediaType != MediaTypeEmpty:
		return nil, fmt.Errorf("%w: config media type %q, want the OCI empty config", ErrArtifactLayout, m.Config.MediaType)
	case !want.AnyType && want.ConfigMediaType != "" && m.Config.MediaType != want.ConfigMediaType:
		return nil, fmt.Errorf("%w: config media type %q, want %s", ErrArtifactLayout, m.Config.MediaType, want.ConfigMediaType)
	case want.Layers == 0 && (len(m.Layers) == 0 || len(m.Layers) > maxArtifactLayers):
		return nil, fmt.Errorf("%w: %d layers, want 1 to %d", ErrArtifactLayout, len(m.Layers), maxArtifactLayers)
	case want.Layers > 0 && len(m.Layers) != want.Layers:
		return nil, fmt.Errorf("%w: %d layers, want %d", ErrArtifactLayout, len(m.Layers), want.Layers)
	}
	if !want.AnyType && want.ConfigMediaType != "" {
		if _, err := ParseDigest(m.Config.Digest); err != nil {
			return nil, fmt.Errorf("%w: config digest: %w", ErrArtifactLayout, err)
		}
		if m.Config.Size <= 0 {
			return nil, fmt.Errorf("%w: config size %d", ErrArtifactLayout, m.Config.Size)
		}
	}
	for i, l := range m.Layers {
		switch {
		case l.MediaType == "":
			return nil, fmt.Errorf("%w: layer %d has no media type", ErrArtifactLayout, i)
		case want.LayerMediaType != "" && l.MediaType != want.LayerMediaType:
			return nil, fmt.Errorf("%w: layer %d media type %q, want %s", ErrArtifactLayout, i, l.MediaType, want.LayerMediaType)
		}
		if _, err := ParseDigest(l.Digest); err != nil {
			return nil, fmt.Errorf("%w: layer %d digest: %w", ErrArtifactLayout, i, err)
		}
		if l.Size < 0 || (l.Size == 0 && !want.AnyType) {
			return nil, fmt.Errorf("%w: layer %d size %d", ErrArtifactLayout, i, l.Size)
		}
	}
	return m.Layers, nil
}

// PinnedImageOptions returns how the image that a Bundle pins by digest is
// pulled (docs/architecture/02-configuration-model.md "Content pinned by
// digest"): an OCI image manifest with exactly one layer, whose bytes are the
// content, its signature checked by v under the Plugin trust policy. More than
// limit bytes, what the source limit leaves, are RZ-CFG-001, bytes that do not
// hash to their digest RZ-CFG-027, and every other deterministic failure is
// RZ-CFG-063, one image past MaxArtifactBytes under a larger limit too.
func PinnedImageOptions(v *SigstoreVerifier, limit int64) ArtifactOptions {
	o := ArtifactOptions{ArtifactLayout: ArtifactLayout{AnyType: true, Layers: 1}, Code: hub.CodePinnedContent, DigestCode: hub.CodePinnedDigest, Verifier: v}
	switch {
	case limit <= 0:
		o.MaxBytes, o.SizeCode = -1, hub.CodePinnedLimit
	case limit <= MaxArtifactBytes:
		o.MaxBytes, o.SizeCode = limit, hub.CodePinnedLimit
	default:
	}
	return o
}

// PullArtifact pulls the OCI artifact whose manifest is m from repo,
// within FetchTimeout: the manifest, by digest, checked against
// o.ArtifactLayout; its signatures under o.Verifier; then each layer by
// digest, all within MaxBytes together. Nothing of the layers is read
// before the signature passes, and nothing past MaxBytes is fetched: the
// descriptors' sizes decide before any layer. The config is never
// fetched. A layout of another kind carries o.Code, content that does not
// hash to its digest o.DigestCode, layers past MaxBytes o.SizeCode and a
// signature that does not pass o.SignatureCode, each deterministic; a
// registry that cannot answer (ErrUnavailable, ErrDenied, ErrNotFound) or
// the time budget passing (ErrTimeout) carries none, so the caller retries.
func PullArtifact(ctx context.Context, repo *Repository, m Descriptor, o ArtifactOptions) (*PulledArtifact, error) {
	if (o.ArtifactType == "" && !o.AnyType) || o.Code == "" {
		return nil, errors.New("signing: PullArtifact needs an artifact type and a code")
	}
	limit := o.limit()
	if m.MediaType == "" {
		m.MediaType = MediaTypeImageManifest
	}
	deterministic := func(err error) error { return errcode.Wrap(o.Code, err) }
	signature := func(err error) error { return errcode.Wrap(cmp.Or(o.SignatureCode, o.Code), err) }
	size := func(err error) error { return errcode.Wrap(cmp.Or(o.SizeCode, o.Code), err) }
	// content is the failure of a fetch: bytes that are not what their digest
	// names, more of them than the fetch takes, or the registry's answer.
	content := func(err error) error {
		switch {
		case errors.Is(err, ErrMismatch):
			return errcode.Wrap(cmp.Or(o.DigestCode, o.Code), err)
		case errors.Is(err, ErrTooLarge):
			return deterministic(err)
		default:
			return err
		}
	}
	var out *PulledArtifact
	err := repo.Within(ctx, FetchTimeout, func(ctx context.Context) error {
		raw, err := repo.FetchManifest(ctx, m)
		if err != nil {
			return content(err)
		}
		descs, err := artifactLayout(raw, o.ArtifactLayout)
		if err != nil {
			return deterministic(err)
		}
		// Each stated size is held against what the layers before it leave: a
		// sum of them could pass the range of an int64.
		left := limit
		for _, d := range descs {
			if d.Size > left {
				return size(fmt.Errorf("%w: the artifact's layers hold more than %d bytes", ErrTooLarge, limit))
			}
			left -= d.Size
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
				return signature(err)
			default:
				return err
			}
		}
		for i, d := range descs {
			dg, _ := ParseDigest(d.Digest)
			data, err := fetchLayer(ctx, repo, Descriptor{MediaType: d.MediaType, Digest: dg, Size: d.Size})
			if err != nil {
				return content(fmt.Errorf("layer %d: %w", i, err))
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
