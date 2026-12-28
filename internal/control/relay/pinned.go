// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// openPinned opens the file that Revisions pin by d in the cache, copying it
// there from the content store first when the cache does not have it.
func (r *Relay) openPinned(ctx context.Context, d revision.Digest) (*os.File, error) {
	return r.cached(d, func() error { return r.fetchPinned(ctx, d) })
}

// fetchPinned brings the pinned file d into the cache: from a file of an
// earlier process that hashes to d, else from the content store, where the
// builder put it. The content store hands out whole objects, so at most
// MaxReads of them are in memory, however many Nodes ask for however many
// files. A file that it does not return yet, as on a replica that lags the
// one that recorded the Revision, is worth another try.
func (r *Relay) fetchPinned(ctx context.Context, d revision.Digest) error {
	if r.cache.holds(d) {
		return nil
	}
	return r.do(ctx, relayref.Pinned+"@"+d.String(), func(ctx context.Context) error {
		if r.cache.check(d) {
			return nil
		}
		select {
		case r.reads <- struct{}{}:
		case <-ctx.Done():
			return fmt.Errorf("relay: %w", ctx.Err())
		}
		defer func() { <-r.reads }()
		err := r.copyPinned(ctx, d)
		if err != nil && ctx.Err() == nil {
			r.log.WarnContext(ctx, "pinned file not read for the Plugin pull relay", "digest", d.String(), catalog.KeyError, err.Error())
		}
		return err
	})
}

// copyPinned copies the content object d into the cache, within the time a
// fetch from a registry may take: the replica may have to ask its peers. The
// cache takes only bytes that hash to d, from here as from a registry.
func (r *Relay) copyPinned(ctx context.Context, d revision.Digest) error {
	ctx, cancel := context.WithTimeout(ctx, signing.FetchTimeout)
	defer cancel()
	o, err := r.o.Store.Content(ctx, d.Bytes())
	if err != nil {
		return fmt.Errorf("relay: read the pinned file %s: %w", d, err)
	}
	if got := revision.Sum(o.Data); got != d {
		return fmt.Errorf("relay: read the pinned file %s: %w: got %s", d, signing.ErrMismatch, got)
	}
	return r.cache.put(d, func(w io.Writer) error {
		_, err := w.Write(o.Data)
		return err
	})
}
