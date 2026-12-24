// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// GitSource is one tracked branch as the leader last found it, so every
// replica shows the state of the Git sources
// (docs/architecture/04-control-plane-and-gitops.md "GitOps model"). The
// leader writes it when the commit or the failure changes, never per poll.
type GitSource struct {
	// URL is the repository's, without credentials, and Branch the tracked
	// branch.
	URL    string `json:"url"`
	Branch string `json:"branch"`
	// Settings is a digest of the settings the branch is tracked with: the
	// files its credentials, host keys and CA come from, and the
	// Environments bound to each of its directories. A change of them is
	// audited, as the settings themselves are process configuration.
	Settings string `json:"settings"`
	// Commit is the branch's newest commit, empty before the first fetch,
	// and At when the leader found it.
	Commit string    `json:"commit,omitempty"`
	At     time.Time `json:"at,omitzero"`
	// Code and Error say why the last fetch failed, RZ-CP-011, and Since
	// when the first of the failures in a row happened; empty while
	// fetches succeed.
	Code  string    `json:"code,omitempty"`
	Error string    `json:"error,omitempty"`
	Since time.Time `json:"since,omitzero"`
}

// GitSourceKey is the key of a tracked branch's record: the first 32
// hexadecimal digits of the SHA-256 of its URL and branch, which hold
// slashes.
func GitSourceKey(url, branch string) string {
	sum := sha256.Sum256([]byte(url + "\n" + branch))
	return hex.EncodeToString(sum[:16])
}

// GitSources returns the record of every tracked branch.
func GitSources(v controlstore.View) ([]GitSource, error) {
	return List[GitSource](v, BucketGitSources, "")
}
