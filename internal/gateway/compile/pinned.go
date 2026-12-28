// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
)

// ErrPinnedUnavailable is the ErrTransient of a compile whose every finding
// is a pinned image that its registry, or the relay, did not answer for
// (RZ-CFG-063), while bytes of another digest, another layout and a
// signature that does not pass stay refused
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
var ErrPinnedUnavailable = fmt.Errorf("%w: a pinned image's registry did not answer", ErrTransient)

// fetch is step 1 of the activation for what the Revision names in a
// registry: every image it pins, whose content reaches the hook of its field
// and then the checks that read it, and every policy artifact of
// policyEngines. It returns the findings of both, sorted, with an error that
// wraps ErrTransient beside them when none reproduces from the Revision. The
// bytes of the pinned files, which share a limit with the images, then stay
// with the Input: a snapshot needs only what the hooks made of them.
func (b *build) fetch(ctx context.Context) (diag.List, error) {
	ds, unanswered, err := b.c.d.Pipeline.FetchPinned(ctx, b.v, b.c.d.PinnedImages, b.in.Files)
	if err != nil {
		return nil, err
	}
	b.b, b.v.PinnedFiles = b.v.Bundle, nil
	found, err := b.policyEngines(ctx)
	transient := errors.Is(err, ErrTransient)
	switch {
	case err != nil && !transient:
		return nil, err
	case len(ds) == 0:
		return found, err
	case !unanswered || (len(found) > 0 && !transient):
		err = nil
	case len(found) > 0:
		err = ErrTransient
	default:
		err = ErrPinnedUnavailable
	}
	ds = slices.Concat(ds, found)
	ds.Sort()
	return ds, err
}

// pinnedNames returns what the Node's artifact cache keeps for the pinned
// content of b: the reference of each image and the digest of each file.
func pinnedNames(b *hub.Bundle) []string {
	pins := pinned.Of(b)
	out := slices.Clone(pins.Images)
	for _, f := range pins.Files {
		out = append(out, f.Digest.String())
	}
	return out
}
