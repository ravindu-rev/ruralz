// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// revisionsResource is the recorded Revisions: what each came from, its
// content, the Bundle resources in it and how it differs from another.
func revisionsResource() resource {
	read := Operation{Method: http.MethodGet, Role: access.RoleViewer, Scoped: true}
	at := func(name, path string) Operation {
		read.Name, read.Path = name, "/api/v1/revisions"+path
		return read
	}
	return resource{
		operations: []Operation{
			at("revisions.list", ""), at("revisions.get", "/{digest}"),
			at("revisions.content", "/{digest}/content"), at("revisions.diff", "/{digest}/diff"),
			at("revisions.resources.list", "/{digest}/resources"), at("revisions.resources.get", "/{digest}/resources/{kind}/{name}"),
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"revisions.list": s.listRevisions, "revisions.get": s.getRevision,
				"revisions.content": s.revisionContent, "revisions.diff": s.revisionDiff,
				"revisions.resources.list": s.listResources, "revisions.resources.get": s.getResource,
			}
		},
	}
}

// revisionPage is a page of Revisions, newest first.
type revisionPage struct {
	Revisions []revisionView `json:"revisions"`
	Next      string         `json:"next,omitempty"`
}

// revisionView is a Revision as one Environment records it.
type revisionView struct {
	Environment string              `json:"environment"`
	Digest      controlstore.Digest `json:"digest"`
	// ID is rev- and the digest's first 12 hexadecimal digits.
	ID         string       `json:"id"`
	RecordedAt time.Time    `json:"recordedAt"`
	Source     fleet.Source `json:"source"`
	// SigningKeyID names the online key that signed it, missing in the
	// moment before Ruralz Control signs it.
	SigningKeyID string `json:"signingKeyId,omitempty"`
	Bytes        int64  `json:"bytes"`
	// SchemaLevels are the lowest a Node serves it with, per apiVersion.
	SchemaLevels map[string]uint32 `json:"schemaLevels"`
	// Impacts are the impact classes of its diff from the Environment's
	// Revision before it, and GrantsCapability reports that this diff grants
	// a Plugin a Capability.
	Impacts          []string `json:"impacts"`
	GrantsCapability bool     `json:"grantsCapability"`
	// Artifacts are the Plugin and policy artifacts it names, and Signatures
	// who signed them, as its online check found.
	Artifacts  []string                  `json:"artifacts"`
	Signatures []fleet.ArtifactSignature `json:"signatures"`
	// InUse reports that a Cluster's assignment or promotion names it, and
	// Tombstoned that nothing returns to it, as it holds a revoked API key
	// hash.
	InUse      bool              `json:"inUse"`
	Tombstoned bool              `json:"tombstoned"`
	Conditions []fleet.Condition `json:"conditions"`
}

// revisionDetail is a Revision with every Environment the principal's roles
// cover that records it, and the content it pins by digest.
type revisionDetail struct {
	revisionView
	Environments []string     `json:"environments"`
	Pinned       []pinnedView `json:"pinned"`
}

// pinnedView is content that resources of a Revision pin by digest.
type pinnedView struct {
	// File is the path of a pinned file below the Bundle root, or Image the
	// reference of a pinned image, whose one layer is the content.
	File  string `json:"file,omitempty"`
	Image string `json:"image,omitempty"`
	// Digest is that of the file's bytes, or of the image's manifest.
	Digest string `json:"digest"`
	// Bytes is the size of the content, missing for a Revision whose record
	// does not hold it.
	Bytes *int64 `json:"bytes,omitempty"`
	// Resources are those that pin it.
	Resources []diag.ResourceID `json:"resources"`
}

const (
	// prefixDigits is how many hexadecimal digits of a digest rev-<12 hex>
	// names a Revision by.
	prefixDigits = 12
	// lookupLimit is how many Revisions a digestPrefix lookup answers: one
	// more than names a Revision, which tells an ambiguous prefix.
	lookupLimit = 2
)

// isDigestPrefix reports whether s is what rev-<12 hex> names a Revision
// by.
func isDigestPrefix(s string) bool {
	return len(s) == prefixDigits && strings.Trim(s, "0123456789abcdef") == ""
}

// viewRevision returns the view of a Revision's record.
func viewRevision(v controlstore.View, p *fleet.Programming, r controlstore.RevisionRecord) (revisionView, error) {
	out := revisionView{Environment: r.Environment, Digest: r.Digest, ID: fleet.DisplayID(r.Digest), RecordedAt: r.RecordedAt}
	meta, err := fleet.MetaOf(r)
	if err != nil {
		return out, err
	}
	out.Source, out.Bytes, out.SchemaLevels, out.GrantsCapability = meta.Source, meta.Bytes, meta.Levels, meta.GrantsCapability
	out.Impacts, out.Artifacts, out.Signatures = present(meta.Impacts), present(meta.Artifacts), present(meta.Signatures)
	signature, _, err := fleet.SignatureOf(v, r.Environment, r.Digest)
	if err != nil {
		return out, err
	}
	out.SigningKeyID = signature.KeyID
	out.InUse, out.Tombstoned = v.RevisionInUse(r.Environment, r.Digest), fleet.Tombstoned(v, r.Environment, r.Digest)
	out.Conditions, err = recorded(p, r)
	return out, err
}

// recorded returns the conditions of a recorded Revision, and of every
// resource in it: only what passes the checks is recorded.
func recorded(p *fleet.Programming, r controlstore.RevisionRecord) ([]fleet.Condition, error) {
	out, err := fleet.SpecConditions(nil)
	if err != nil {
		return nil, err
	}
	programmed, err := p.Of(r.Environment, r.Digest)
	return append(out, programmed), err
}

// hexOf returns a digest's 64 hexadecimal digits.
func hexOf(d controlstore.Digest) string { return strings.TrimPrefix(d.String(), "sha256:") }

// newest sorts Revisions of several Environments by when they were
// recorded, newest first.
func newest(all []controlstore.RevisionRecord) {
	slices.SortFunc(all, func(a, b controlstore.RevisionRecord) int { return strings.Compare(revisionKey(b), revisionKey(a)) })
}

// revisionKey is a Revision's sort key and cursor.
func revisionKey(r controlstore.RevisionRecord) string {
	return fmt.Sprintf("%020d/%s/%s", r.Index, r.Environment, hexOf(r.Digest))
}

// covered returns the recorded Revisions keep names of the Environments the
// principal's roles cover, newest first; a non-empty environment limits
// them to that one.
func covered(v controlstore.View, req *request, environment string, keep func(controlstore.RevisionRecord) bool) []controlstore.RevisionRecord {
	var out []controlstore.RevisionRecord
	for _, e := range v.Environments() {
		if environment != "" && e != environment || !req.covers(e, "") {
			continue
		}
		for _, r := range v.Revisions(e) {
			if keep == nil || keep(r) {
				out = append(out, r)
			}
		}
	}
	newest(out)
	return out
}

// listRevisions lists the Revisions of the Environments the principal's
// roles cover, newest first, or those a digestPrefix names.
func (s *Server) listRevisions(w http.ResponseWriter, req *request) error {
	q := req.r.URL.Query()
	prefix := q.Get("digestPrefix")
	if prefix != "" && !isDigestPrefix(prefix) {
		return errcode.Errorf(access.CodeInvalid, "digestPrefix is the first 12 hexadecimal digits of a digest, in lower case")
	}
	out := revisionPage{Revisions: []revisionView{}}
	if err := s.read(func(v controlstore.View) error {
		var page []controlstore.RevisionRecord
		if prefix == "" {
			var err error
			if page, out.Next, err = paged(req.r, covered(v, req, q.Get("environment"), nil), true, revisionKey); err != nil {
				return err
			}
		} else {
			page = lookup(v, req, q.Get("environment"), prefix)
		}
		programming, err := fleet.NewProgramming(v, s.o.Live)
		if err != nil {
			return err
		}
		for _, r := range page {
			view, err := viewRevision(v, programming, r)
			if err != nil {
				return err
			}
			out.Revisions = append(out.Revisions, view)
		}
		return nil
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// lookup returns the Revisions whose digest starts with prefix, each once
// with its newest record, at most lookupLimit of them.
func lookup(v controlstore.View, req *request, environment, prefix string) []controlstore.RevisionRecord {
	var out []controlstore.RevisionRecord
	for _, r := range covered(v, req, environment, func(r controlstore.RevisionRecord) bool { return strings.HasPrefix(hexOf(r.Digest), prefix) }) {
		if slices.ContainsFunc(out, func(o controlstore.RevisionRecord) bool { return o.Digest == r.Digest }) {
			continue
		}
		if out = append(out, r); len(out) == lookupLimit {
			break
		}
	}
	return out
}

// revision returns the records of the Revision a request names, newest
// first: those of the environment parameter's Environment, or without one
// those of every Environment the principal's roles cover.
func (s *Server) revision(v controlstore.View, req *request, digest, environment string) ([]controlstore.RevisionRecord, error) {
	d, err := digestValue("the digest", digest)
	if err != nil {
		return nil, err
	}
	if environment != "" {
		if err := req.allow(req.op.Role, environment, ""); err != nil {
			return nil, err
		}
	}
	out := covered(v, req, environment, func(r controlstore.RevisionRecord) bool { return r.Digest == d })
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: Revision %s", access.ErrNotFound, d)
	}
	return out, nil
}

// named returns the newest record of the Revision a request's path names.
func (s *Server) named(req *request) (controlstore.RevisionRecord, error) {
	var out controlstore.RevisionRecord
	err := s.read(func(v controlstore.View) error {
		records, err := s.revision(v, req, req.r.PathValue("digest"), req.r.URL.Query().Get("environment"))
		if err == nil {
			out = records[0]
		}
		return err
	})
	return out, err
}

// getRevision answers one Revision.
func (s *Server) getRevision(w http.ResponseWriter, req *request) error {
	out := revisionDetail{Environments: []string{}}
	var record controlstore.RevisionRecord
	if err := s.read(func(v controlstore.View) error {
		records, err := s.revision(v, req, req.r.PathValue("digest"), req.r.URL.Query().Get("environment"))
		if err != nil {
			return err
		}
		record = records[0]
		programming, err := fleet.NewProgramming(v, s.o.Live)
		if err != nil {
			return err
		}
		if out.revisionView, err = viewRevision(v, programming, record); err != nil {
			return err
		}
		for _, r := range covered(v, req, "", func(r controlstore.RevisionRecord) bool { return r.Digest == record.Digest }) {
			out.Environments = append(out.Environments, r.Environment)
		}
		slices.Sort(out.Environments)
		return nil
	}); err != nil {
		return err
	}
	var err error
	if out.Pinned, err = s.pinnedBy(req.r.Context(), record); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// pinnedBy returns what a Revision pins by digest: the files by path, then
// the images. The canonical content says which resource pins what, and the
// Revision's record how large it is.
func (s *Server) pinnedBy(ctx context.Context, r controlstore.RevisionRecord) ([]pinnedView, error) {
	out := []pinnedView{}
	meta, err := fleet.MetaOf(r)
	if err != nil {
		return nil, err
	}
	// The record names every pinned file, and every image among its artifacts,
	// so most Revisions need no look at their content.
	if len(r.Pinned) == 0 && len(meta.Artifacts) == 0 {
		return out, nil
	}
	o, err := s.o.Store.Content(ctx, r.Digest)
	if err != nil {
		return nil, err
	}
	holders, err := pinned.Holders(o.Data)
	if err != nil {
		return nil, fmt.Errorf("rest: the content of Revision %s: %w", r.Digest, err)
	}
	at := map[v1alpha1.PinnedContent]int{}
	for _, h := range holders {
		i, seen := at[h.Pin]
		if !seen {
			i = len(out)
			at[h.Pin] = i
			view := pinnedView{File: h.Pin.File, Image: h.Pin.Image, Digest: h.Pin.Digest}
			if _, digest, ok := strings.Cut(h.Pin.Image, "@"); ok {
				view.Digest = digest
			}
			if size, ok := meta.PinnedBytes[hub.PinnedName(&h.Pin)]; ok {
				view.Bytes = &size
			}
			out = append(out, view)
		}
		out[i].Resources = append(out[i].Resources, diag.ResourceID{Kind: string(h.Kind), Name: h.Name})
	}
	slices.SortFunc(out, func(a, b pinnedView) int {
		return cmp.Or(strings.Compare(a.Image, b.Image), strings.Compare(a.File, b.File), strings.Compare(a.Digest, b.Digest))
	})
	return out, nil
}

// revisionContent answers a Revision's exact ruralz.canonical.v1 bytes,
// which hash to its digest.
func (s *Server) revisionContent(w http.ResponseWriter, req *request) error {
	r, err := s.named(req)
	if err != nil {
		return err
	}
	return s.writeContent(w, req, r.Digest)
}

// writeContent answers a JSON content object as it is stored.
func (s *Server) writeContent(w http.ResponseWriter, req *request, d controlstore.Digest) error {
	o, err := s.o.Store.Content(req.r.Context(), d)
	if err != nil {
		return err
	}
	return writeRaw(w, o.Data)
}

// writeRaw answers JSON bytes as they are.
func writeRaw(w http.ResponseWriter, data []byte) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(data)
	return err
}

// revisionDiff answers the ruralz.diff.v1 diff to a Revision, from the one
// the from parameter names or, without it, from the Environment's Revision
// before it, whose diff the builder stored.
func (s *Server) revisionDiff(w http.ResponseWriter, req *request) error {
	q := req.r.URL.Query()
	to, err := s.named(req)
	if err != nil {
		return err
	}
	base := builder.Recorded{}
	switch from, environment := q.Get("from"), q.Get("fromEnvironment"); {
	case from != "":
		if err := s.read(func(v controlstore.View) error {
			records, err := s.revision(v, req, from, environment)
			if err == nil {
				base = builder.Recorded{Environment: records[0].Environment, Digest: records[0].Digest}
			}
			return err
		}); err != nil {
			return err
		}
	case environment != "":
		return errcode.Errorf(access.CodeInvalid, "fromEnvironment names the Environment of from, which is missing")
	case !to.Diff.IsZero():
		return s.writeContent(w, req, to.Diff)
	}
	g, err := s.gitOps()
	if err != nil {
		return err
	}
	diff, err := g.Builder.Diff(req.r.Context(), base, builder.Recorded{Environment: to.Environment, Digest: to.Digest})
	if err != nil {
		return err
	}
	return writeRaw(w, diff)
}

// resourcePage is a page of the resources in a Revision by kind and name.
type resourcePage struct {
	Resources []resourceView `json:"resources"`
	Next      string         `json:"next,omitempty"`
}

// resourceView is one Bundle resource in its canonical form, with its
// status conditions.
type resourceView struct {
	Resource   json.RawMessage   `json:"resource"`
	Conditions []fleet.Condition `json:"conditions"`
}

// canonicalResource is a resource of a Revision's content.
type canonicalResource struct {
	kind, name string
	raw        json.RawMessage
}

// resources returns the resources of the Revision a request names, by kind
// and name, and the conditions they share: a Revision is programmed as a
// whole.
func (s *Server) resources(req *request) ([]canonicalResource, []fleet.Condition, error) {
	r, err := s.named(req)
	if err != nil {
		return nil, nil, err
	}
	var conditions []fleet.Condition
	if err := s.read(func(v controlstore.View) error {
		programming, err := fleet.NewProgramming(v, s.o.Live)
		if err != nil {
			return err
		}
		conditions, err = recorded(programming, r)
		return err
	}); err != nil {
		return nil, nil, err
	}
	o, err := s.o.Store.Content(req.r.Context(), r.Digest)
	if err != nil {
		return nil, nil, err
	}
	var content struct {
		Resources []json.RawMessage `json:"resources"`
	}
	if err := json.Unmarshal(o.Data, &content); err != nil {
		return nil, nil, fmt.Errorf("rest: the content of Revision %s: %w", r.Digest, err)
	}
	out := make([]canonicalResource, len(content.Resources))
	for i, raw := range content.Resources {
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, nil, fmt.Errorf("rest: a resource of Revision %s: %w", r.Digest, err)
		}
		out[i] = canonicalResource{kind: head.Kind, name: head.Metadata.Name, raw: raw}
	}
	slices.SortFunc(out, func(a, b canonicalResource) int { return strings.Compare(a.key(), b.key()) })
	return out, conditions, nil
}

// key is a resource's sort key and cursor.
func (r canonicalResource) key() string { return r.kind + "/" + r.name }

// listResources lists the resources of a Revision, those of one kind with a
// kind parameter.
func (s *Server) listResources(w http.ResponseWriter, req *request) error {
	all, conditions, err := s.resources(req)
	if err != nil {
		return err
	}
	if kind := req.r.URL.Query().Get("kind"); kind != "" {
		all = slices.DeleteFunc(all, func(r canonicalResource) bool { return r.kind != kind })
	}
	page, next, err := paged(req.r, all, false, canonicalResource.key)
	if err != nil {
		return err
	}
	out := resourcePage{Resources: make([]resourceView, len(page)), Next: next}
	for i, r := range page {
		out.Resources[i] = resourceView{Resource: r.raw, Conditions: conditions}
	}
	return writeJSON(w, http.StatusOK, out)
}

// getResource answers one resource of a Revision.
func (s *Server) getResource(w http.ResponseWriter, req *request) error {
	all, conditions, err := s.resources(req)
	if err != nil {
		return err
	}
	kind, name := req.r.PathValue("kind"), req.r.PathValue("name")
	i := slices.IndexFunc(all, func(r canonicalResource) bool { return r.kind == kind && r.name == name })
	if i < 0 {
		return fmt.Errorf("%w: %s %s in the Revision", access.ErrNotFound, kind, name)
	}
	return writeJSON(w, http.StatusOK, resourceView{Resource: all[i].raw, Conditions: conditions})
}
