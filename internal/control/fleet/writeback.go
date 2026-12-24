// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"cmp"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// WriteBack is a commit Ruralz Control made for a user of the Bundle editor
// and pushed to a branch of its own
// (docs/architecture/04-control-plane-and-gitops.md "Ruralz Console
// write-back and other sources"). Wherever the commit is merged with its ID,
// the user is its author, verified: the record is made before the push, so
// nobody merges a commit whose author is not known yet.
type WriteBack struct {
	Commit string `json:"commit"`
	// Base is the commit of the tracked branch it was made on.
	Base string `json:"base"`
	// URL is the repository's, and Branch the branch the commit was pushed
	// to.
	URL    string `json:"url"`
	Branch string `json:"branch"`
	// Environment is the one whose Bundle was edited, and User who did.
	Environment string    `json:"environment"`
	User        string    `json:"user"`
	At          time.Time `json:"at"`
}

// WriteBacksKept is how many write-backs the leader remembers (target): the
// commit of an older one that is merged late counts as unverified.
const WriteBacksKept = 1000

// WriteBackOf returns the write-back that made a commit, false for a commit
// Ruralz Control did not make.
func WriteBackOf(v controlstore.View, commit string) (WriteBack, bool, error) {
	w, _, ok, err := Get[WriteBack](v, BucketWriteBacks, commit)
	return w, ok, err
}

// StaleWriteBacks returns the ops that delete the oldest write-backs, so
// that room for one more is left within WriteBacksKept.
func StaleWriteBacks(v controlstore.View) ([]controlstore.Op, error) {
	all, err := List[WriteBack](v, BucketWriteBacks, "")
	if err != nil || len(all) < WriteBacksKept {
		return nil, err
	}
	slices.SortFunc(all, func(a, b WriteBack) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Commit, b.Commit)) })
	var ops []controlstore.Op
	for _, w := range all[:len(all)-WriteBacksKept+1] {
		ops = append(ops, controlstore.Delete{Bucket: BucketWriteBacks, Key: w.Commit})
	}
	return ops, nil
}
