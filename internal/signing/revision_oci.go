// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// The layout of an OCI Revision (docs/architecture/08-security-and-
// identity.md "Signed Revisions and Plugin artifacts"): an OCI image
// manifest of artifact type ArtifactTypeRevision, the OCI empty config,
// and one layer of media type MediaTypeCanonical holding the Revision's
// ruralz.canonical.v1 bytes, so the layer's digest is the Revision digest.
// One layer of media type MediaTypePinned follows for each file the Revision
// pins by digest, whose digest is the pin, in the order of the digests and
// titled with the first path the Bundle pins it at.
const (
	// ArtifactTypeRevision is the artifact type of an OCI Revision.
	ArtifactTypeRevision = "application/vnd.ruralz.revision.v1"
	// MediaTypeCanonical is the media type of its first layer.
	MediaTypeCanonical = "application/vnd.ruralz.canonical.v1+json"
	// MediaTypePinned is the media type of the layer of a pinned file.
	MediaTypePinned = "application/vnd.ruralz.pinned.v1"
)

// maxFileFetches bounds the pinned files of one Revision that a pull fetches
// at once.
const maxFileFetches = 4

// ErrLayout reports a manifest that is not an OCI Revision: RZ-CFG-027,
// as content that cannot be the Revision it names.
var ErrLayout = errors.New("signing: the manifest is not an OCI Revision")

// layoutError returns the RZ-CFG-027 of another layout.
func layoutError(format string, args ...any) error {
	return errcode.Wrap(CodeRevision, fmt.Errorf("%w: %s", ErrLayout, fmt.Sprintf(format, args...)))
}

// RevisionLayers reads manifest, the bytes of an OCI Revision's manifest,
// and returns the descriptor of its first layer, whose digest is the
// Revision digest, and those of the pinned files that follow it. A manifest
// of another layout is RZ-CFG-027 matching ErrLayout; whether the Revision
// pins the files only its content tells.
func RevisionLayers(manifest []byte) (content Descriptor, files []LayerDescriptor, err error) {
	fail := func(format string, args ...any) (Descriptor, []LayerDescriptor, error) {
		return Descriptor{}, nil, layoutError(format, args...)
	}
	var m referrerManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return fail("not JSON: %v", err)
	}
	switch {
	case m.SchemaVersion != 2 || m.MediaType != MediaTypeImageManifest:
		return fail("schema version %d and media type %q, want an OCI image manifest", m.SchemaVersion, m.MediaType)
	case m.ArtifactType != ArtifactTypeRevision:
		return fail("artifact type %q, want %s", m.ArtifactType, ArtifactTypeRevision)
	case m.Config.MediaType != MediaTypeEmpty:
		return fail("config media type %q, want the OCI empty config", m.Config.MediaType)
	case len(m.Layers) == 0:
		return fail("no layer")
	case m.Layers[0].MediaType != MediaTypeCanonical:
		return fail("layer media type %q, want %s", m.Layers[0].MediaType, MediaTypeCanonical)
	}
	d, err := ParseDigest(m.Layers[0].Digest)
	if err != nil {
		return fail("layer digest: %v", err)
	}
	if m.Layers[0].Size <= 0 {
		return fail("layer size %d", m.Layers[0].Size)
	}
	for i, l := range m.Layers[1:] {
		if l.MediaType != MediaTypePinned {
			return fail("layer %d media type %q, want %s", i+1, l.MediaType, MediaTypePinned)
		}
		fd, err := ParseDigest(l.Digest)
		if err != nil {
			return fail("layer %d digest: %v", i+1, err)
		}
		if l.Size < 0 {
			return fail("layer %d size %d", i+1, l.Size)
		}
		if i > 0 && pinned.Compare(files[i-1].Digest, fd) >= 0 {
			return fail("layer %d, %s, does not follow %s in the order of the digests", i+1, fd, files[i-1].Digest)
		}
		files = append(files, LayerDescriptor{Descriptor: Descriptor{MediaType: MediaTypePinned, Digest: fd, Size: l.Size}, Title: l.Annotations[AnnotationTitle]})
	}
	return Descriptor{MediaType: MediaTypeCanonical, Digest: d, Size: m.Layers[0].Size}, files, nil
}

// PullOptions configures PullRevision.
type PullOptions struct {
	// Verifier checks the manifest's signatures under the OCI Revision
	// trust policy; nil checks none, as the trust policy's mode off
	// orders, which is a degraded state of the caller's to raise.
	Verifier *SigstoreVerifier
	// Environment is the Node's Environment, which a signature must bind.
	Environment string
	// AnyEnvironment takes a Revision whatever Environment its signatures
	// bind, or none, as a reader that serves no Environment does (ruralz
	// bundle diff): Environment and Mark are then not read.
	AnyEnvironment bool
	// Mark is the Node's high-water mark of Environment.
	Mark Mark
	// MaxContentBytes bounds the Revision's content and the files it pins
	// together; zero or more than MaxArtifactBytes means MaxArtifactBytes.
	MaxContentBytes int64
}

// PulledRevision is an OCI Revision pulled and checked.
type PulledRevision struct {
	// Manifest is the manifest pulled.
	Manifest Descriptor
	// Revision is the Revision's digest, its layer's.
	Revision revision.Digest
	// Content is the Revision's ruralz.canonical.v1 bytes, which hash to
	// Revision.
	Content []byte
	// Files are the pinned files the artifact holds, in the order of their
	// digests, which each hashes to, at the first path the Revision pins it
	// at. A pin without its layer is not among them.
	Files []hub.PinnedFile
	// Binding is what the signature bound, nil without a Verifier and under
	// AnyEnvironment.
	Binding *Binding
	// Signatures are the signatures that verified, none without a Verifier;
	// Bindings returns what they bind.
	Signatures []Signature
}

// PullRevision pulls the OCI Revision whose manifest is m from repo,
// within FetchTimeout: the manifest, checked against RevisionLayers'
// layout; its signatures under o.Verifier, bound to o.Environment above
// o.Mark (BindRevision) unless o.AnyEnvironment; then the content and the
// files it pins, by digest, within MaxContentBytes together. Nothing of the
// layers is read before the signature passes. A layout, a layer that nothing
// pins among it, or content that does not match is RZ-CFG-027 and a signature
// that does not pass RZ-CFG-033, each deterministic; a registry that cannot
// answer (ErrUnavailable, ErrDenied, ErrNotFound) or the time budget passing
// (ErrTimeout) carries no RZ code, so the caller polls again. A pin without
// its layer is RZ-CFG-063 once the content runs through the pipeline, at the
// pin (PulledRevision.Pinned).
func PullRevision(ctx context.Context, repo *Repository, m Descriptor, o PullOptions) (*PulledRevision, error) {
	limit := o.MaxContentBytes
	if limit <= 0 || limit > MaxArtifactBytes {
		limit = MaxArtifactBytes
	}
	if m.MediaType == "" {
		m.MediaType = MediaTypeImageManifest
	}
	var out *PulledRevision
	err := repo.Within(ctx, FetchTimeout, func(ctx context.Context) error {
		raw, err := repo.FetchManifest(ctx, m)
		if err != nil {
			return contentFailure(err)
		}
		layer, files, err := RevisionLayers(raw)
		if err != nil {
			return err
		}
		left := limit - layer.Size
		for _, f := range files {
			if left >= 0 {
				left -= f.Size
			}
		}
		if left < 0 {
			return errcode.Wrap(CodeRevision, fmt.Errorf("%w: the Revision and the files it pins hold more than %d bytes", ErrTooLarge, limit))
		}
		p := &PulledRevision{Manifest: m, Revision: layer.Digest}
		if o.Verifier != nil && o.Verifier.Mode() != ModeOff {
			res, err := o.Verifier.VerifyReferrers(ctx, repo, m)
			if err != nil {
				return err
			}
			p.Signatures = res.Valid
			if !o.AnyEnvironment {
				b, err := BindRevision(res.Valid, o.Environment, o.Mark, m.Digest)
				if err != nil {
					return err
				}
				p.Binding = &b
			}
		}
		content, err := repo.FetchBlob(ctx, layer, limit)
		if err != nil {
			return contentFailure(err)
		}
		p.Content = content
		if p.Files, err = pullFiles(ctx, repo, content, files); err != nil {
			return err
		}
		out = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Pinned returns where the pipeline finds the files that the Revision pins:
// the layers of its artifact.
func (p *PulledRevision) Pinned() pinned.Source {
	return pinned.NewContents(p.Files, "has no layer in the OCI Revision")
}

// pullFiles fetches layers, the files of an OCI Revision, each of which
// content pins. A panic of a fetch ends the others and goes on in pullFiles
// (docs/architecture/03-data-plane.md "Goroutines").
func pullFiles(ctx context.Context, repo *Repository, content []byte, layers []LayerDescriptor) ([]hub.PinnedFile, error) {
	if len(layers) == 0 {
		return nil, nil
	}
	pins, err := pinned.InContent(content)
	if err != nil {
		return nil, errcode.Wrap(CodeRevision, err)
	}
	paths := make(map[revision.Digest]string, len(pins.Files))
	for _, f := range pins.Files {
		paths[f.Digest] = f.Path
	}
	out := make([]hub.PinnedFile, len(layers))
	for i, l := range layers {
		path, ok := paths[l.Digest]
		if !ok {
			return nil, layoutError("layer %d, %s, is no file that the Revision pins", i+1, l.Digest)
		}
		out[i] = hub.PinnedFile{Digest: l.Digest, Path: path}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	fetches, fetching := goroutine.NewGroup(ctx)
	next := make(chan int)
	for range min(maxFileFetches, len(layers)) {
		fetches.Go(func() {
			for i := range next {
				data, err := fetchLayer(fetching, repo, layers[i].Descriptor)
				if err != nil {
					cancel(contentFailure(fmt.Errorf("pinned file %q: %w", out[i].Path, err)))
					return
				}
				out[i].Data = data
			}
		})
	}
	for i := range layers {
		select {
		case next <- i:
		case <-fetching.Done():
		}
	}
	close(next)
	fetches.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return out, nil
}

// fetchLayer fetches the layer d, which holds exactly d.Size bytes: a file
// may be empty, a size that FetchBlob takes as unknown.
func fetchLayer(ctx context.Context, repo *Repository, d Descriptor) ([]byte, error) {
	data, err := repo.FetchBlob(ctx, d, max(d.Size, 1))
	if err == nil && int64(len(data)) != d.Size {
		return nil, fmt.Errorf("%w: blob %s holds %d bytes, its descriptor says %d", ErrMismatch, d.Digest.Short(), len(data), d.Size)
	}
	return data, err
}

// contentFailure gives a fetch error its meaning for a Revision: content
// that does not hash to its digest or passes its limit is RZ-CFG-027;
// anything else, such as a registry that cannot answer, passes as is.
func contentFailure(err error) error {
	if errors.Is(err, ErrMismatch) || errors.Is(err, ErrTooLarge) {
		return errcode.Wrap(CodeRevision, err)
	}
	return err
}
