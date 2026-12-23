// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"net/http"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// changesResource is the Bundle editor's: the files of an Environment's
// Bundle at the tracked branch, the check of an edit, and its write-back.
func changesResource() resource {
	return resource{
		operations: []Operation{
			{Name: "changes.files", Method: http.MethodGet, Path: "/api/v1/changes/files", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "changes.file", Method: http.MethodGet, Path: "/api/v1/changes/file", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "changes.validate", Method: http.MethodPost, Path: "/api/v1/changes/validate", Role: access.RoleViewer, Scoped: true, Placing: Leader, MaxBody: maxEditBody},
			{Name: "changes.create", Method: http.MethodPost, Path: "/api/v1/changes", Role: access.RoleEditor, Scoped: true, Placing: Leader, MaxBody: maxEditBody},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"changes.files": s.listFiles, "changes.file": s.getFile, "changes.validate": s.validateChange, "changes.create": s.createChange,
			}
		},
	}
}

// bundleFiles is the file list of an Environment's Bundle.
type bundleFiles struct {
	bundleAt
	Files []bundleFile `json:"files"`
	// Truncated reports that the list is cut at gitops.MaxFiles.
	Truncated bool `json:"truncated,omitempty"`
}

// bundleAt names an Environment's Bundle at a commit.
type bundleAt struct {
	Environment string `json:"environment"`
	// URL, Branch and Directory are where the Bundle is, Tip is the
	// branch's newest fetched commit and Commit the one the files are of.
	URL       string `json:"url"`
	Branch    string `json:"branch"`
	Directory string `json:"directory"`
	Tip       string `json:"tip"`
	Commit    string `json:"commit"`
}

// bundleFile is one file of a bundleFiles.
type bundleFile struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// atOf names b.
func atOf(b *gitops.Bundle) bundleAt {
	return bundleAt{Environment: b.Environment.Name, URL: b.URL, Branch: b.Branch, Directory: b.Directory, Tip: b.Tip, Commit: b.Commit}
}

// listFiles lists the files of an Environment's Bundle at a commit.
func (s *Server) listFiles(w http.ResponseWriter, req *request) error {
	b, err := s.bundle(req)
	if err != nil {
		return err
	}
	files, truncated, err := b.List()
	if err != nil {
		return err
	}
	out := bundleFiles{bundleAt: atOf(b), Files: make([]bundleFile, len(files)), Truncated: truncated}
	for i, f := range files {
		out.Files[i] = bundleFile(f)
	}
	return writeJSON(w, http.StatusOK, out)
}

// fileContent is one file with its content: text when that is UTF-8, else
// base64.
type fileContent struct {
	Commit string  `json:"commit"`
	Path   string  `json:"path"`
	Text   *string `json:"text,omitempty"`
	Base64 []byte  `json:"base64,omitempty"`
}

// getFile answers one file of an Environment's Bundle at a commit.
func (s *Server) getFile(w http.ResponseWriter, req *request) error {
	b, err := s.bundle(req)
	if err != nil {
		return err
	}
	out := fileContent{Commit: b.Commit, Path: req.r.URL.Query().Get("path")}
	data, err := b.File(out.Path)
	if err != nil {
		return err
	}
	if utf8.Valid(data) {
		text := string(data)
		out.Text = &text
	} else {
		out.Base64 = data
	}
	return writeJSON(w, http.StatusOK, out)
}

// bundle returns the Bundle a request's environment and commit parameters
// name.
func (s *Server) bundle(req *request) (*gitops.Bundle, error) {
	g, err := s.gitOps()
	if err != nil {
		return nil, err
	}
	q := req.r.URL.Query()
	environment := q.Get("environment")
	if environment == "" {
		return nil, errcode.Errorf(access.CodeInvalid, "the environment parameter is missing")
	}
	if err := req.allow(req.op.Role, environment, ""); err != nil {
		return nil, err
	}
	return g.Source.Bundle(environment, q.Get("commit"), nil)
}

// change is an edit of an Environment's Bundle as a request carries it.
type change struct {
	environment, base, message string
	online                     bool
	files                      []gitops.EditedFile
}

// receiveChange reads an edit. The members message and online belong to one
// operation each, which known names.
func (s *Server) receiveChange(req *request, known string) (c change, done func(), err error) {
	done, err = s.receive(req, func(dec *json.Decoder, name string) (bool, error) {
		var err error
		switch name {
		case "environment":
			err = dec.Decode(&c.environment)
		case "base":
			err = dec.Decode(&c.base)
		case "files":
			c.files, err = edits(dec)
		case known:
			if name == "online" {
				err = dec.Decode(&c.online)
			} else {
				err = dec.Decode(&c.message)
			}
		default:
			return false, nil
		}
		return true, err
	})
	if err != nil {
		return c, nil, err
	}
	if c.environment == "" {
		done()
		return c, nil, errcode.Errorf(access.CodeInvalid, "a change names its environment")
	}
	return c, done, nil
}

// checkedChange is the outcome of an edit's check: what Ruralz Control would
// build of it.
type checkedChange struct {
	bundleAt
	Valid bool `json:"valid"`
	// Digest is the Revision the edit renders to, missing when an offline
	// check failed.
	Digest controlstore.Digest `json:"digest,omitzero"`
	// Code is the first error's, and Diagnostics are the findings, as
	// ruralz bundle validate --output json prints them.
	Code        string          `json:"code,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics"`
	// Diff is the ruralz.diff.v1 diff from the Environment's newest
	// Revision, missing with Digest.
	Diff json.RawMessage `json:"diff,omitempty"`
}

// validateChange renders an edit as the builder would, and records nothing.
// The online check, which fetches with Ruralz Control's credentials, needs
// the role that submits a change.
func (s *Server) validateChange(w http.ResponseWriter, req *request) error {
	g, err := s.gitOps()
	if err != nil {
		return err
	}
	c, done, err := s.receiveChange(req, "online")
	if err != nil {
		return err
	}
	defer done()
	role := req.op.Role
	if c.online {
		role = access.RoleEditor
	}
	if err := req.allow(role, c.environment, ""); err != nil {
		return err
	}
	b, err := g.Source.Bundle(c.environment, c.base, c.files)
	if err != nil {
		return err
	}
	p, err := g.Builder.Preview(req.r.Context(), b.Environment, b.Files, c.online)
	if err != nil {
		return err
	}
	out := checkedChange{bundleAt: atOf(b), Valid: p.Succeeded(), Digest: p.Digest(), Code: p.Code(), Diff: p.Diff}
	if out.Diagnostics, err = p.Diagnostics(); err != nil {
		return err
	}
	if out.Diagnostics == nil {
		out.Diagnostics = json.RawMessage("[]")
	}
	return writeJSON(w, http.StatusOK, out)
}

// createChange commits an edit for its user and pushes it to a branch of its
// own.
func (s *Server) createChange(w http.ResponseWriter, req *request) error {
	g, err := s.gitOps()
	if err != nil {
		return err
	}
	c, done, err := s.receiveChange(req, "message")
	if err != nil {
		return err
	}
	defer done()
	if err := req.allow(req.op.Role, c.environment, ""); err != nil {
		return err
	}
	written, err := g.Source.Submit(req.r.Context(), gitops.Submission{
		Environment: c.environment, Base: c.base, Files: c.files, Message: c.message, User: req.principal.User, By: req.by(),
	})
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, written)
}
