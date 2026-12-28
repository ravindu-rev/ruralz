// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package artifact

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// pinnedKind is an image that a Bundle pins by digest, of at most limit bytes:
// any OCI image manifest with one layer, whose bytes are the content. Bytes of
// another digest are RZ-CFG-027, more than limit RZ-CFG-001, and every other
// deterministic failure is RZ-CFG-063.
func pinnedKind(limit int64) kind {
	o := signing.PinnedImageOptions(nil, limit)
	return kind{
		name: "pinned", layout: o.ArtifactLayout, code: o.Code, sizeCode: o.SizeCode, digestCode: o.DigestCode,
		maxBytes: min(max(limit, 0), signing.MaxArtifactBytes),
	}
}

// Pinned returns the Node's side of content pinned by digest on s.
func (s *Store) Pinned() Pinned { return Pinned{s: s} }

// Pinned finds the content that Revisions pin by digest
// (docs/architecture/02-configuration-model.md "Content pinned by digest")
// for a Node. As hub.PinnedImages it fetches the pinned images of an
// activation, as pinned.Source it finds the pinned files of a Revision that
// came without them, one of Ruralz Control, Last-Known-Good or the candidate
// of a handover, and Keep makes the cache hold both, so that a restart needs
// no fetch.
type Pinned struct{ s *Store }

var (
	_ hub.PinnedImages = Pinned{}
	_ pinned.Source    = Pinned{}
)

// Fetch returns the content of the image that a Bundle pins: from the cache
// when its entry verifies, else pulled, verified under the Plugin trust
// policy and cached as policy artifacts are. Another layout, a signature that
// does not pass, and a registry that the egress guard keeps the Node from
// asking, are RZ-CFG-063, more than limit bytes RZ-CFG-001, and bytes of
// another digest RZ-CFG-027; a registry or relay that does not answer carries
// no code.
func (p Pinned) Fetch(ctx context.Context, image string, limit int64) ([]byte, error) {
	layers, err := p.s.pull(ctx, image, revision.Digest{}, pinnedKind(limit))
	if err != nil {
		return nil, refused(err)
	}
	return layers[0].Data, nil
}

// refused codes a fetch that the egress guard refused: no registry was asked,
// so asking again finds nothing else.
func refused(err error) error {
	if _, coded := errcode.CodeOf(err); !coded && errors.Is(err, egress.ErrDenied) {
		return errcode.Wrap(hub.CodePinnedContent, err)
	}
	return err
}

// Key names a pinned file by its digest, whatever its path.
func (Pinned) Key(_ string, d revision.Digest) string { return d.String() }

// Read returns the pinned file of digest d from the cache. In Control mode a
// file that is not there, or whose bytes changed there, comes through the
// relay, which serves what Ruralz Control recorded with the Revision, and is
// cached: an error without a code is then a relay that does not answer or
// does not serve the file yet. In file mode nothing else holds the file, so
// one that is not there is RZ-CFG-063 and one whose bytes changed RZ-CFG-027.
func (p Pinned) Read(ctx context.Context, _ string, d revision.Digest, limit int64) ([]byte, error) {
	data, err := p.s.cached(d, limit)
	switch {
	case err == nil:
		return data, nil
	case errors.Is(err, errBlobLarge):
		return nil, pinned.ErrLimit
	case p.s.cfg.Relay == nil:
		return nil, notCached(err)
	}
	if data, err = p.s.relayed(ctx, d, limit); err != nil {
		return nil, err
	}
	if err := p.s.keep(d, data); err != nil {
		p.s.log.WarnContext(ctx, "artifact cache write failed", "pinned", d.String(), catalog.KeyError, err.Error())
	}
	return data, nil
}

// notCached is the error of a pinned file for which the cache is the only
// place, err being why it is not there.
func notCached(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return pinned.Unavailable("is not in the artifact cache", "", nil)
	case errors.Is(err, errBlobOther):
		return errcode.Wrap(hub.CodePinnedDigest, err)
	case errors.Is(err, errBlobKind):
		return pinned.Unavailable("is no regular file in the artifact cache", "", nil)
	default:
		return pinned.Unavailable("cannot be read from the artifact cache", "", err)
	}
}

// relayed fetches the pinned file of digest d through the relay, within the
// limit and signing.FetchTimeout. Bytes of another digest are RZ-CFG-027.
func (s *Store) relayed(ctx context.Context, d revision.Digest, limit int64) ([]byte, error) {
	repo, end, err := s.relay(relayref.Pinned)
	if err != nil {
		return nil, throughRelay(err)
	}
	defer end()
	var data []byte
	err = repo.Within(ctx, signing.FetchTimeout, func(ctx context.Context) (err error) {
		// A fetch wants a positive limit, and the empty file passes one of 0.
		data, err = repo.FetchBlob(ctx, signing.Descriptor{Digest: d}, max(limit, 1))
		return err
	})
	switch {
	case errors.Is(err, signing.ErrMismatch):
		return nil, errcode.Wrap(hub.CodePinnedDigest, throughRelay(err))
	case errors.Is(err, signing.ErrTooLarge), err == nil && int64(len(data)) > limit:
		return nil, pinned.ErrLimit
	case err != nil:
		return nil, throughRelay(err)
	default:
		return data, nil
	}
}

// keep makes the cache hold data as the blob of digest d, to which it must
// hash.
func (s *Store) keep(d revision.Digest, data []byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return s.put(d, data)
}

// Keep makes the cache hold everything that a Revision pins, so that a
// restart finds it without a fetch (docs/architecture/03-data-plane.md
// "Activation"): the files of pins with their content, each unless it is
// there, and the images, each pulled again when the cache lost a part of it
// or never took it. It returns the first error.
func (p Pinned) Keep(ctx context.Context, pins pinned.Pins) error {
	for _, f := range pins.Files {
		if _, ok := p.s.blob(f.Digest, int64(len(f.Data))); ok {
			continue
		}
		if revision.Sum(f.Data) != f.Digest {
			return fmt.Errorf("artifact: keep the pinned file %q: its bytes do not hash to %s", f.Path, f.Digest)
		}
		if err := p.s.keep(f.Digest, f.Data); err != nil {
			return fmt.Errorf("artifact: keep the pinned file %q: %w", f.Path, err)
		}
	}
	for _, image := range pins.Images {
		_, unwritten, err := p.s.load(ctx, image, revision.Digest{}, pinnedKind(signing.MaxArtifactBytes))
		if err := errors.Join(err, unwritten); err != nil {
			return fmt.Errorf("artifact: keep the pinned image %s: %w", image, err)
		}
	}
	return nil
}
