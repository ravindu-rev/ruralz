// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// MaxSequenceTags bounds the tags of a repository NextSequence reads
// (target, docs/reference/01-cli-and-api-surface.md "Bundle verbs in
// detail").
const MaxSequenceTags = 10_000

// sequenceWorkers is how many tags or manifests NextSequence asks the
// registry about at a time.
const sequenceWorkers = 8

// ErrSequenceExhausted reports a repository whose highest signed sequence
// is the highest a sequence holds, so no push can sign one above it.
var ErrSequenceExhausted = errors.New("signing: the repository's highest sequence is the highest there is")

// Bindings returns what the valid signatures bind: one Binding for each
// Environment they name, at the highest sequence that names it, ordered by
// Environment. A signature without both annotations in their forms binds
// nothing.
func Bindings(valid []Signature) []Binding {
	var out []Binding
	for _, s := range valid {
		b, reason := bindingOf(s)
		if reason != "" {
			continue
		}
		i := slices.IndexFunc(out, func(o Binding) bool { return o.Environment == b.Environment })
		switch {
		case i < 0:
			out = append(out, b)
		case b.Sequence > out[i].Sequence:
			out[i] = b
		}
	}
	slices.SortFunc(out, func(a, b Binding) int { return cmp.Compare(a.Environment, b.Environment) })
	return out
}

// NextSequence returns the sequence the next push of environment's Revision
// to repo signs: one more than the highest sequence a signature valid under
// v names for environment on the manifests repo's tags name, 1 when none
// does. It lists every tag (ErrTooLarge past MaxSequenceTags), resolves
// each, and checks the signatures of each manifest once, whatever number of
// tags name it. A repository that does not exist yet, a tag deleted
// meanwhile, a tag that names no OCI image manifest, as a referrers tag
// does not, and a manifest without a valid signature name no sequence. A
// registry that cannot answer fails the lookup, since the answer it holds
// back could name the highest sequence, and a Node refuses the Revision of
// a lower one; so does a policy of mode off (ErrPolicy), which checks no
// signature.
func NextSequence(ctx context.Context, repo *Repository, v *SigstoreVerifier, environment string) (uint64, error) {
	if v.Mode() == ModeOff {
		return 0, fmt.Errorf("%w: mode off checks no signature, so no sequence is known", ErrPolicy)
	}
	tags, err := repo.Tags(ctx, MaxSequenceTags)
	switch {
	case errors.Is(err, ErrNotFound):
		return 1, nil
	case err != nil:
		return 0, err
	}
	resolved := make([]Descriptor, len(tags))
	err = each(ctx, len(tags), func(ctx context.Context, i int) error {
		d, err := repo.Resolve(ctx, tags[i])
		switch {
		case errors.Is(err, ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		resolved[i] = d
		return nil
	})
	if err != nil {
		return 0, err
	}
	manifests := make([]Descriptor, 0, len(resolved))
	seen := make(map[revision.Digest]bool, len(resolved))
	for _, d := range resolved {
		if d.MediaType == MediaTypeImageManifest && !seen[d.Digest] {
			seen[d.Digest] = true
			manifests = append(manifests, d)
		}
	}
	var highest atomic.Uint64
	err = each(ctx, len(manifests), func(ctx context.Context, i int) error {
		res, err := v.VerifyReferrers(ctx, repo, manifests[i])
		if err != nil {
			if _, unsigned := errcode.CodeOf(err); unsigned {
				return nil
			}
			return err
		}
		for _, b := range Bindings(res.Valid) {
			if b.Environment != environment {
				continue
			}
			for {
				old := highest.Load()
				if b.Sequence <= old || highest.CompareAndSwap(old, b.Sequence) {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if highest.Load() == math.MaxUint64 {
		return 0, ErrSequenceExhausted
	}
	return highest.Load() + 1, nil
}

// each runs fn for every index below n, sequenceWorkers at a time, and
// waits for every call it started. The first error cancels the context of
// the others and is returned; no call starts after it. A panic does the same
// and goes on in each (docs/architecture/03-data-plane.md "Goroutines").
func each(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		next  atomic.Int64
		once  sync.Once
		first error
	)
	workers, calls := goroutine.NewGroup(ctx)
	for range min(n, sequenceWorkers) {
		workers.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= n || calls.Err() != nil {
					return
				}
				if err := fn(calls, i); err != nil {
					once.Do(func() { first = err })
					cancel()
					return
				}
			}
		})
	}
	workers.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}
