// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	// pushing principal, or the namespace, empty for the cluster-scoped
	// Environment and Cluster objects.
	Name string `json:"name"`
	// Path is the Bundle's directory in the repository, empty for other
	// kinds and for a definition.
	Path string `json:"path,omitempty"`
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
	// signature whose key is registered to User, or User's own REST API
	// request. An object's field managers never do: a client names its own.
	Verified bool `json:"verified,omitempty"`
}

// ChangeRef identifies a change wherever it is built: the commit, pushed
// source tree or object set that promotion moves from one Environment to
// the next. It says nothing of where the change was read: a commit is one
// change in every repository that has it, as is a source tree whoever
// pushes it, and as are equal objects in two namespaces.
type ChangeRef struct {
	Kind SourceKind
	Ref  string
}

// Change returns the change s is of.
func (s Source) Change() ChangeRef { return ChangeRef{Kind: s.Kind, Ref: s.Ref} }

// Describe names the change in audit entries, logs and messages.
func (s Source) Describe() string {
	switch s.Kind {
	case SourceGit:
		return "commit " + s.Ref
	case SourcePush:
		return "pushed source tree " + s.Ref
	default:
		return "object set " + s.Ref + " of " + s.Origin()
	}
}

// Origin names where the change was read or who sent it: the repository's
// URL, the pushing principal, or the Kubernetes objects of a CRD source.
func (s Source) Origin() string {
	switch {
	case s.Kind != SourceCRD:
		return s.Name
	case s.Name == "":
		return "the Environment and Cluster objects"
	default:
		return "namespace " + s.Name
	}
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

// Bounds of a Source, so the records that hold it stay well within one
// entry of the Control Store.
const (
	// MaxAuthors is how many authors without a user a Source names. Authors
	// with one are always kept, as they decide who may approve.
	MaxAuthors = 64
	// maxSubject and maxAuthorText bound a title, and an author's name and
	// email address, in bytes.
	maxSubject    = 200
	maxAuthorText = 256
)

// Bounded returns s within its bounds: each author once, a user's authorship
// verified when any of theirs is, authors without a user past MaxAuthors
// counted by one more unverified author, and longer texts cut.
func (s Source) Bounded() Source {
	s.Subject = clip(s.Subject, maxSubject)
	s.Authors = bounded(s.Authors, MaxAuthors)
	return s
}

// bounded returns authors as Bounded says, with at most limit of them
// without a user.
func bounded(authors []Author, limit int) []Author {
	var users, others []Author
	left := 0
	for _, a := range authors {
		a.Name, a.Email = clip(a.Name, maxAuthorText), clip(a.Email, maxAuthorText)
		switch {
		case a.User != "":
			i := slices.IndexFunc(users, func(o Author) bool { return o.User == a.User })
			if i < 0 {
				users = append(users, a)
			} else if a.Verified && !users[i].Verified {
				users[i] = a
			}
		case slices.Contains(others, a):
		case len(others) == limit:
			left++
		default:
			others = append(others, a)
		}
	}
	if left > 0 {
		others = append(others, Author{Name: "and " + strconv.Itoa(left) + " more"})
	}
	return slices.Concat(users, others)
}

// clip cuts s to at most n bytes of valid UTF-8, at a character's end.
func clip(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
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
	// Signatures are what the online check found of the signatures of the
	// Artifacts, in their order; those it checked none of, under a Plugin
	// trust policy of mode off, are missing.
	Signatures []ArtifactSignature `json:"signatures,omitempty"`
	// PinnedBytes is the size of all content that the Revision pins by
	// digest: of a file by its digest, and of an image by its reference
	// without the tag (hub.PinnedName).
	PinnedBytes map[string]int64 `json:"pinnedBytes,omitempty"`
}

// ArtifactSignature is who signed an artifact, as the online check found
// under the Plugin trust policy.
type ArtifactSignature struct {
	// Artifact is as RevisionMeta.Artifacts names it.
	Artifact string `json:"artifact"`
	// Signers name who made each signature that verified: "<issuer>
	// <subject>" for a keyless one, "key sha256:<64 hex>" for a key.
	Signers []string `json:"signers,omitempty"`
	// Unverified is why no signature verified under mode warn.
	Unverified string `json:"unverified,omitempty"`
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
	// Inputs is the digest of what the build read beside the source, the
	// Environment's overlay and variables: the same source builds again
	// when they change.
	Inputs controlstore.Digest `json:"inputs"`
	// Levels is the schema level per apiVersion the build rendered at. A
	// failed build of the same source is made again when they change, which
	// a finalized upgrade does; a recorded Revision is never rendered again
	// (docs/engineering/04-release-versioning-and-compatibility.md "Ruralz
	// Control upgrades").
	Levels map[string]uint32 `json:"levels"`
	// Digest is the recorded Revision's, zero for a failed build.
	Digest controlstore.Digest `json:"digest"`
	// Code is the first error's RZ code of a failed build. Diagnostics are
	// the findings of the build, as ruralz bundle validate --output json
	// prints them: a failed one's errors, and the warnings of either.
	Code        string          `json:"code,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
	// Retry reports a failure another build of the same source may not
	// repeat, such as a registry that did not answer: the builder tries
	// again.
	Retry bool `json:"retry,omitempty"`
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
