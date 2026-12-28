// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// descriptorPin is an Upstream's grpc.descriptors.
type descriptorPin struct {
	upstream string
	content  *v1alpha1.PinnedContent
}

// descriptorPins returns the descriptor sets that the Upstreams of b pin, in
// the order of the Upstreams' names.
func descriptorPins(b *hub.Bundle) []descriptorPin {
	var out []descriptorPin
	for _, r := range b.Resources() {
		u, ok := hub.Object[v1alpha1.Upstream](r)
		if ok && u.Spec.GRPC != nil && u.Spec.GRPC.Descriptors != nil {
			out = append(out, descriptorPin{upstream: r.Name, content: u.Spec.GRPC.Descriptors})
		}
	}
	return out
}

// pinnedContent finds what a Bundle pins by digest once ruralzd serves it
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
type pinnedContent struct {
	// bundle is the source: a file is read from its path under a directory,
	// or beside a one-file Bundle.
	bundle string
	// data is the data directory of the ruralzd that serves the Bundle,
	// which has fetched and verified the images and keeps them in its
	// artifact cache.
	data string
}

// sets reads the descriptor sets of pins.
func (c pinnedContent) sets(ctx context.Context, pins []descriptorPin) []pinnedSet {
	out := make([]pinnedSet, 0, len(pins))
	for _, pin := range pins {
		s := pinnedSet{upstream: pin.upstream}
		b, shown, err := c.read(pin.content)
		if err != nil {
			s.err = fmt.Errorf("%s %w", shown, err)
		} else if s.set, err = parseDescriptors(ctx, b); err != nil {
			s.err = fmt.Errorf("%s: %w", shown, err)
		}
		out = append(out, s)
	}
	return out
}

// read returns the content of p and what messages call it. The text of its
// error completes a sentence that starts with that.
func (c pinnedContent) read(p *v1alpha1.PinnedContent) (b []byte, shown string, err error) {
	if p.Image != "" {
		b, err = c.image(p.Image)
		return b, p.Image, err
	}
	dir := c.bundle
	if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
		dir = filepath.Dir(dir)
	}
	b, err = readPinned(filepath.Join(dir, filepath.FromSlash(p.File)), p.Digest)
	return b, p.File, err
}

// image returns the content of the pinned image ref: an image manifest with
// exactly one layer, whose bytes are the content.
func (c pinnedContent) image(ref string) ([]byte, error) {
	_, digest, _ := strings.Cut(ref, "@")
	b, err := c.blob(digest)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Layers []struct {
			Digest string `json:"digest"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(b, &manifest); err != nil || len(manifest.Layers) != 1 {
		return nil, errors.New("is no image manifest with exactly one layer")
	}
	return c.blob(manifest.Layers[0].Digest)
}

// blob returns the blob of digest from the artifact cache.
func (c pinnedContent) blob(digest string) ([]byte, error) {
	d, err := revision.Parse(digest)
	if err != nil {
		return nil, fmt.Errorf("names the digest %q, which is none", digest)
	}
	b, err := readPinned(filepath.Join(c.data, filepath.FromSlash(nodedir.OCICacheDir), d.Hex()), digest)
	if err != nil {
		return nil, fmt.Errorf("is not in the artifact cache of ruralzd: %w", err)
	}
	return b, nil
}

// readPinned returns the content of the regular file path, whose bytes hash to
// digest. A symbolic link is followed, as a one-file Bundle allows one: the
// digest says what the content is, wherever it lies.
func readPinned(path, digest string) ([]byte, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("cannot be read: %w", err)
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("cannot be read: %w", err)
	}
	defer func() { _ = root.Close() }()
	b, err := readRegular(root, filepath.Base(path), filepath.Base(path), maxHeld)
	if err != nil {
		return nil, fmt.Errorf("cannot be read: %w", err)
	}
	if revision.Sum(b).String() != digest {
		return nil, errors.New("does not hash to its digest")
	}
	return b, nil
}
