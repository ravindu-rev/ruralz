// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// offer is what the relay serves under one repository to the Nodes of one
// Environment: the artifacts the recorded Revisions of the Environment name
// there, or, under relayref.Pinned, the files they pin.
type offer struct {
	artifacts []signing.Reference
	files     map[revision.Digest]bool
}

// retained is what the recorded Revisions name and pin, by Environment and by
// the repository the relay serves it under. It is read from the Control
// Store again when that changed, decoding only new records.
type retained struct {
	mu sync.Mutex
	// at and whole are the index and the generation of the state that it was
	// read from, once read is true.
	at, whole uint64
	read      bool
	// gen counts the changes of revisions.
	gen       uint64
	revisions map[recordKey]record
	// repositories holds an Environment's artifacts by relay repository,
	// the newest Revision's first and each once, and files the digests of
	// the files it pins; what refresh once made of them does not change.
	repositories map[string]map[string][]signing.Reference
	files        map[string]map[revision.Digest]bool
}

// recordKey names one recording of a Revision: recorded again, it gets
// another index.
type recordKey struct {
	environment string
	digest      controlstore.Digest
	index       uint64
}

// record is what one recorded Revision names and pins, or why that cannot be
// read.
type record struct {
	artifacts []signing.Reference
	files     []revision.Digest
	err       error
}

func newRetained() *retained { return &retained{revisions: map[recordKey]record{}} }

// under returns what environment's Nodes are served under repository. No
// artifact's repository is relayref.Pinned.
func (t *retained) under(v controlstore.View, environment, repository string) offer {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refresh(v)
	if repository == relayref.Pinned {
		return offer{files: t.files[environment]}
	}
	return offer{artifacts: t.repositories[environment][repository]}
}

// all returns every artifact and every pinned file, the generation they
// belong to, and an error when a record cannot be read, whose artifacts are
// then missing. The caller owns the result.
func (t *retained) all(v controlstore.View) (offer, uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refresh(v)
	seen := map[string]bool{}
	out := offer{files: map[revision.Digest]bool{}}
	var errs []error
	for _, rec := range t.revisions {
		if rec.err != nil {
			errs = append(errs, rec.err)
		}
		for _, ref := range rec.artifacts {
			if name := ref.String(); !seen[name] {
				seen[name] = true
				out.artifacts = append(out.artifacts, ref)
			}
		}
		for _, d := range rec.files {
			out.files[d] = true
		}
	}
	return out, t.gen, errors.Join(errs...)
}

// refresh reads v unless it was read from that state already. A regional relay may
// get one of other Clusters at the same index.
func (t *retained) refresh(v controlstore.View) {
	if t.read && t.at == v.Index() && t.whole == v.Generation() {
		return
	}
	next := make(map[recordKey]record, len(t.revisions))
	repositories, files := map[string]map[string][]signing.Reference{}, map[string]map[revision.Digest]bool{}
	for _, env := range v.Environments() {
		byName, pinned := map[string][]signing.Reference{}, map[revision.Digest]bool{}
		seen := map[string]bool{}
		for _, r := range v.Revisions(env) {
			key := recordKey{environment: env, digest: r.Digest, index: r.Index}
			rec, ok := t.revisions[key]
			if !ok {
				rec = decode(r)
			}
			next[key] = rec
			for _, d := range rec.files {
				pinned[d] = true
			}
			for _, ref := range rec.artifacts {
				name := ref.String()
				repository, err := relayref.Repository(ref.Registry, ref.Repository)
				if err != nil || seen[name] {
					continue
				}
				seen[name] = true
				byName[repository] = append(byName[repository], ref)
			}
		}
		repositories[env], files[env] = byName, pinned
	}
	if !t.read || !maps.EqualFunc(t.revisions, next, func(record, record) bool { return true }) {
		t.gen++
	}
	t.at, t.whole, t.read, t.revisions, t.repositories, t.files = v.Index(), v.Generation(), true, next, repositories, files
}

// decode reads the files a recorded Revision pins and the artifacts its
// metadata names.
func decode(r controlstore.RevisionRecord) record {
	var rec record
	for _, p := range r.Pinned {
		d, err := revision.Parse(p.String())
		if err != nil {
			return record{err: fmt.Errorf("relay: Revision %s of %s: %w", r.Digest, r.Environment, err)}
		}
		rec.files = append(rec.files, d)
	}
	meta, err := fleet.MetaOf(r)
	if err != nil {
		rec.err = err
		return rec
	}
	for _, s := range meta.Artifacts {
		ref, err := signing.ParseReference(s)
		if err == nil && ref.Digest.IsZero() {
			err = errors.New("no digest")
		}
		if err == nil {
			_, err = relayref.Repository(ref.Registry, ref.Repository)
		}
		if err != nil {
			rec.err = errors.Join(rec.err, fmt.Errorf("relay: Revision %s of %s names the artifact %q: %w", r.Digest, r.Environment, s, err))
			continue
		}
		rec.artifacts = append(rec.artifacts, signing.Reference{Registry: ref.Registry, Repository: ref.Repository, Digest: ref.Digest})
	}
	return rec
}
