// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// retained is the artifacts the recorded Revisions name, by Environment
// and by the repository the relay serves them under. It is read from the
// Control Store again when that changed, decoding only new records.
type retained struct {
	mu sync.Mutex
	// at is the Control Store index it was read at, once read is true.
	at   uint64
	read bool
	// gen counts the changes of revisions.
	gen       uint64
	revisions map[recordKey]record
	// repositories holds an Environment's artifacts by relay repository,
	// the newest Revision's first and each once.
	repositories map[string]map[string][]signing.Reference
}

// recordKey names one recording of a Revision: recorded again, it gets
// another index.
type recordKey struct {
	environment string
	digest      controlstore.Digest
	index       uint64
}

// record is what one recorded Revision names, or why that cannot be read.
type record struct {
	artifacts []signing.Reference
	err       error
}

func newRetained() *retained { return &retained{revisions: map[recordKey]record{}} }

// under returns the artifacts of environment served under repository.
func (t *retained) under(v controlstore.View, environment, repository string) []signing.Reference {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refresh(v)
	return t.repositories[environment][repository]
}

// all returns every artifact, the generation it belongs to, and an error
// when a record cannot be read, whose artifacts are then missing.
func (t *retained) all(v controlstore.View) ([]signing.Reference, uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refresh(v)
	seen := map[string]bool{}
	var refs []signing.Reference
	var errs []error
	for _, rec := range t.revisions {
		if rec.err != nil {
			errs = append(errs, rec.err)
		}
		for _, ref := range rec.artifacts {
			if name := ref.String(); !seen[name] {
				seen[name] = true
				refs = append(refs, ref)
			}
		}
	}
	return refs, t.gen, errors.Join(errs...)
}

// refresh reads v unless it was read at v's index already.
func (t *retained) refresh(v controlstore.View) {
	if t.read && t.at == v.Index() {
		return
	}
	next := make(map[recordKey]record, len(t.revisions))
	repositories := map[string]map[string][]signing.Reference{}
	for _, env := range v.Environments() {
		byName := map[string][]signing.Reference{}
		seen := map[string]bool{}
		for _, r := range v.Revisions(env) {
			key := recordKey{environment: env, digest: r.Digest, index: r.Index}
			rec, ok := t.revisions[key]
			if !ok {
				rec = decode(r)
			}
			next[key] = rec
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
		repositories[env] = byName
	}
	if !t.read || !maps.EqualFunc(t.revisions, next, func(record, record) bool { return true }) {
		t.gen++
	}
	t.at, t.read, t.revisions, t.repositories = v.Index(), true, next, repositories
}

// decode reads the artifacts a recorded Revision's metadata names.
func decode(r controlstore.RevisionRecord) record {
	meta, err := fleet.MetaOf(r)
	if err != nil {
		return record{err: err}
	}
	var rec record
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
