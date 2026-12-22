// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package gitops is Ruralz Control's Git source
// (docs/architecture/04-control-plane-and-gitops.md "GitOps model"): it
// fetches the tracked branches that git.* of the process configuration
// names, over HTTPS or SSH, into bounded bare repositories, reads commits
// as Git objects and never as a working tree, tells who made the commits
// between two Revisions, and pushes the Bundle editor's commits to
// branches of their own. The Controller runs on the leader: it applies the
// Environments and Clusters of control/ and builds each Environment's
// Bundle at every new commit.
package gitops
