// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// SourceKind is where a change came from.
type SourceKind string

// Source kinds.
const (
	// SourceGit is a commit of a tracked branch.
	SourceGit SourceKind = "git"
	// SourcePush is a Bundle ruralz bundle push sent.
	SourcePush SourceKind = "push"
	// SourceCRD is the object set of a bound Kubernetes namespace.
	SourceCRD SourceKind = "crd"
)

// Source is the change a Revision or a definition came from. Ref is what
// promotion moves from one Environment to the next: a commit, or, in its
// place, the digest of a pushed source tree or of a CRD object set.
type Source struct {
	Kind SourceKind `json:"kind"`
	// Name names the source: the repository's URL without credentials, the
	// pushing principal, or the namespace.
	Name string `json:"name"`
	// Ref is a commit ID, or sha256: and 64 hex digits.
	Ref string `json:"ref"`
	// Subject is the commit's title, empty for other kinds.
	Subject string `json:"subject,omitempty"`
	// Time is the commit's or the change's time.
	Time time.Time `json:"time"`
	// Authors are everyone who authored, committed, wrote back or pushed
	// any part of the change; none of them may approve it.
	Authors []Author `json:"authors,omitempty"`
}

// Author is one author of a change.
type Author struct {
	// User is the Ruralz Console user the author is, empty when the source
	// ties it to none.
	User string `json:"user,omitempty"`
	// Name and Email are what the source calls the author, such as a
	// commit's; neither grants or blocks an approval.
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
	// Verified reports that the source proves the authorship: a commit
	// signature whose key is registered to User, User's own REST API
	// request, or the Kubernetes API's record of who changed an object.
	Verified bool `json:"verified,omitempty"`
}

// Authored reports whether user authored any part of the change.
func (s Source) Authored(user string) bool {
	return user != "" && slices.ContainsFunc(s.Authors, func(a Author) bool { return a.User == user })
}

// ApprovalsNeeded is how many distinct approvers the change needs where
// approval is required: two when any authorship is not verified or there
// is none, so a spoofed email neither grants nor blocks an approval.
func (s Source) ApprovalsNeeded() int {
	if len(s.Authors) == 0 || slices.ContainsFunc(s.Authors, func(a Author) bool { return !a.Verified }) {
		return 2
	}
	return 1
}

// RevisionMeta is the builder's metadata of a recorded Revision, the Meta
// of its controlstore.RevisionRecord.
type RevisionMeta struct {
	Source Source `json:"source"`
	// Levels is, per apiVersion, the lowest schema level that serves every
	// field the Revision uses: no Rollout starts while a member serves less
	// (RZ-CFG-024).
	Levels map[string]uint32 `json:"levels"`
	// Impacts are the impact classes of the diff from the Environment's
	// Revision before it, such as security.
	Impacts []string `json:"impacts,omitempty"`
	// GrantsCapability reports that the diff grants a Plugin a Capability.
	GrantsCapability bool `json:"grantsCapability,omitempty"`
	// Bytes is the size of the canonical content.
	Bytes int64 `json:"bytes"`
	// Artifacts are the Plugin and policy artifacts the Revision names,
	// each as REGISTRY/REPOSITORY@sha256:<64 hex> with the registry in lower
	// case, sorted and once each: the Plugin pull relay serves and keeps
	// them while the Revision is recorded.
	Artifacts []string `json:"artifacts,omitempty"`
}

// MetaOf decodes a Revision record's metadata.
func MetaOf(r controlstore.RevisionRecord) (RevisionMeta, error) {
	var m RevisionMeta
	if err := json.Unmarshal(r.Meta, &m); err != nil {
		return RevisionMeta{}, fmt.Errorf("fleet: the metadata of Revision %s of %s: %w", r.Digest, r.Environment, err)
	}
	return m, nil
}

// Build is one attempt to build an Environment's Revision from a change:
// recorded at Digest, or failed with Code and the diagnostics. The newest
// build of a change stands for it.
type Build struct {
	ID          string    `json:"id"`
	Environment string    `json:"environment"`
	Source      Source    `json:"source"`
	At          time.Time `json:"at"`
	// Digest is the recorded Revision's, zero for a failed build.
	Digest controlstore.Digest `json:"digest"`
	// Code is the first error's RZ code and Diagnostics the diagnostics of
	// a failed build, as ruralz bundle validate --format json prints them.
	Code        string          `json:"code,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
}

// Succeeded reports whether the build recorded a Revision.
func (b Build) Succeeded() bool { return !b.Digest.IsZero() }

// BuildsKept is how many builds of an Environment the leader keeps
// (target).
const BuildsKept = 50

// Builds returns an Environment's builds, newest first.
func Builds(v controlstore.View, environment string) ([]Build, error) {
	out, err := List[Build](v, BucketBuilds, Under(environment))
	slices.Reverse(out)
	return out, err
}

// SignatureOf returns the signed Revision record of a recorded Revision,
// which every Snapshot and Delta carries; false before the builder signed
// it.
func SignatureOf(v controlstore.View, environment string, d controlstore.Digest) (signed.Envelope, bool, error) {
	env, _, ok, err := Get[signed.Envelope](v, BucketRevisionSignatures, Key(environment, d.String()))
	return env, ok, err
}

// Tombstone marks a Revision that stopped being a rollback target because
// it holds a revoked API key hash: a rollback or revert to it is refused
// with RZ-CP-023.
type Tombstone struct {
	Environment string              `json:"environment"`
	Digest      controlstore.Digest `json:"digest"`
	// Cluster and Sequence name the revocation entry of the hash.
	Cluster  string    `json:"cluster"`
	Sequence uint64    `json:"sequence"`
	At       time.Time `json:"at"`
}

// Tombstoned reports whether a Revision stopped being a rollback target.
func Tombstoned(v controlstore.View, environment string, d controlstore.Digest) bool {
	_, ok := v.Record(BucketTombstones, Key(environment, d.String()))
	return ok
}
