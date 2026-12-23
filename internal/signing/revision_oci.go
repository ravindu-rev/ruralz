// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// The layout of an OCI Revision (docs/architecture/08-security-and-
// identity.md "Signed Revisions and Plugin artifacts"): an OCI image
// manifest of artifact type ArtifactTypeRevision, the OCI empty config,
// and one layer of media type MediaTypeCanonical holding the Revision's
// ruralz.canonical.v1 bytes, so the layer's digest is the Revision digest.
const (
	// ArtifactTypeRevision is the artifact type of an OCI Revision.
	ArtifactTypeRevision = "application/vnd.ruralz.revision.v1"
	// MediaTypeCanonical is the media type of its one layer.
	MediaTypeCanonical = "application/vnd.ruralz.canonical.v1+json"
)

// ErrLayout reports a manifest that is not an OCI Revision: RZ-CFG-027,
// as content that cannot be the Revision it names.
var ErrLayout = errors.New("signing: the manifest is not an OCI Revision")

// RevisionLayer reads manifest, the bytes of an OCI Revision's manifest,
// and returns the descriptor of its layer, whose digest is the Revision
// digest. A manifest of another layout is RZ-CFG-027 matching ErrLayout.
func RevisionLayer(manifest []byte) (Descriptor, error) {
	fail := func(format string, args ...any) (Descriptor, error) {
		return Descriptor{}, errcode.Wrap(CodeRevision, fmt.Errorf("%w: %s", ErrLayout, fmt.Sprintf(format, args...)))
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
	case len(m.Layers) != 1:
		return fail("%d layers, want one", len(m.Layers))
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
	return Descriptor{MediaType: MediaTypeCanonical, Digest: d, Size: m.Layers[0].Size}, nil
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
	// MaxContentBytes bounds the Revision's content; zero or more than
	// MaxArtifactBytes means MaxArtifactBytes.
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
	// Binding is what the signature bound, nil without a Verifier and under
	// AnyEnvironment.
	Binding *Binding
	// Signatures are the signatures that verified, none without a Verifier;
	// Bindings returns what they bind.
	Signatures []Signature
}

// PullRevision pulls the OCI Revision whose manifest is m from repo,
// within FetchTimeout: the manifest, checked against RevisionLayer's
// layout; its signatures under o.Verifier, bound to o.Environment above
// o.Mark (BindRevision) unless o.AnyEnvironment; then the layer, by
// digest, within MaxContentBytes. Nothing of the content is read before
// the signature passes. A layout or content that does not match is
// RZ-CFG-027 and a signature that does not pass RZ-CFG-033, each
// deterministic; a registry that cannot answer (ErrUnavailable, ErrDenied,
// ErrNotFound) or the time budget passing (ErrTimeout) carries no RZ code,
// so the caller polls again.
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
		layer, err := RevisionLayer(raw)
		if err != nil {
			return err
		}
		if layer.Size > limit {
			return errcode.Wrap(CodeRevision, fmt.Errorf("%w: the Revision holds %d bytes, more than %d", ErrTooLarge, layer.Size, limit))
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
		out = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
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
