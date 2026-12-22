// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
)

// maxWalk bounds the commits one walk of a branch's history reads
// (target).
const maxWalk = 20_000

// Change is one commit of a Span.
type Change struct {
	ID string
	*gitsig.Commit
}

// Span is the commits a branch gained since an earlier one: those reachable
// from its tip and not from the earlier commit, as git log EARLIER..TIP
// lists them.
type Span struct {
	Commits []Change
	// Complete reports that the walk read all of them: the earlier commit
	// is an ancestor of the tip, and nothing between them is missing.
	Complete bool
	// Truncated reports that the walk met the end of the fetched history,
	// so a deeper fetch may complete it.
	Truncated bool
}

// Since returns the commits tip has and base has not. An incomplete span
// says so instead of failing: the history was rewritten, or base is further
// below the tip than was fetched.
func (r *Repo) Since(ctx context.Context, tip, base string) (Span, error) {
	tip, base = strings.ToLower(tip), strings.ToLower(base)
	if tip == base {
		return Span{Complete: true}, nil
	}
	budget := maxWalk
	// The ancestors of base, base included, are what the branch had before.
	// The parents of its oldest fetched commits are among them, though the
	// repository does not hold those.
	before := map[string]bool{}
	if err := r.walk(ctx, base, before, &budget, func(string, *gitsig.Commit, bool) bool { return true }); err != nil {
		return Span{}, err
	}
	var out Span
	reached, readable := false, true
	err := r.walk(ctx, tip, map[string]bool{}, &budget, func(id string, c *gitsig.Commit, missing bool) bool {
		switch {
		case before[id]:
			reached = reached || id == base
			return false
		case missing:
			out.Truncated = true
			return false
		}
		// An object that is no commit Git writes hides its parents.
		readable = readable && c != nil
		out.Commits = append(out.Commits, Change{ID: id, Commit: c})
		return c != nil
	})
	if err != nil {
		return Span{}, err
	}
	out.Complete = reached && readable && !out.Truncated && budget > 0
	return out, nil
}

// walk visits the commits reachable from start, start first and each once,
// while visit returns true for the commit whose parents come next. A commit
// the repository does not hold is visited with missing, and an object that
// does not parse as a commit with a nil commit. budget is lowered by every
// commit read, and at 0 the walk ends.
func (r *Repo) walk(ctx context.Context, start string, seen map[string]bool, budget *int, visit func(id string, c *gitsig.Commit, missing bool) bool) error {
	queue := []string{start}
	seen[start] = true
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := queue[0]
		queue = queue[1:]
		if *budget == 0 {
			return nil
		}
		*budget--
		if !plumbing.IsHash(id) {
			visit(id, nil, true)
			continue
		}
		c, err := r.Commit(id)
		switch {
		case errors.Is(err, errMissing):
			visit(id, nil, true)
			continue
		case errors.Is(err, gitsig.ErrCommit), errors.Is(err, errKind), isTooLarge(err):
			visit(id, nil, false)
			continue
		case err != nil:
			return err
		}
		if !visit(id, c, false) {
			continue
		}
		for _, p := range c.Parents {
			if !seen[p] {
				seen[p] = true
				queue = append(queue, p)
			}
		}
	}
	return nil
}

// isTooLarge reports a sizeError.
func isTooLarge(err error) bool {
	var e *sizeError
	return errors.As(err, &e)
}
