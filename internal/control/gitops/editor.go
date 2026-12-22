// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

const (
	// MaxFiles is the most files a Bundle's listing names (target), as many
	// as the configuration loader reads of one.
	MaxFiles = 20_000
	// mailDomain is the domain of the email addresses in the commits of a
	// write-back, which no mail server can hold (RFC 6761).
	mailDomain = "ruralz.invalid"
	// recordTimeout bounds the record of a failed write-back, which is made
	// also when the request that asked for it has ended.
	recordTimeout = 10 * time.Second
)

// Bundle is the source files of an Environment's Bundle at one commit of
// its tracked branch, as the Bundle editor reads them.
type Bundle struct {
	// Environment is the applied definition.
	Environment fleet.Environment
	// URL, Branch and Directory name the Bundle, Tip is the branch's newest
	// fetched commit and Commit the one the files are of.
	URL, Branch, Directory string
	Tip, Commit            string
	// Files is the directory rooted at ruralz.yaml.
	Files *Tree
}

// File is one regular file of a Bundle's directory.
type File struct {
	// Path is slash-separated and relative to the directory.
	Path  string
	Bytes int64
}

// Bundle returns the source files of an Environment's Bundle at a commit of
// its tracked branch, "" for the newest one, with edits applied as Submit
// would commit them. An unknown Environment or commit is access.ErrNotFound,
// an Environment without a Git source or an edit that cannot be made
// RZ-CP-025, and a branch that could not be fetched or read RZ-CP-011.
func (c *Controller) Bundle(environment, commit string, edits []EditedFile) (*Bundle, error) {
	env, r, repo, out, err := c.bundleOf(environment)
	if err != nil {
		return nil, err
	}
	out.Environment, out.Commit = env, out.Tip
	if commit != "" {
		if err := checkCommitID(commit); err != nil {
			return nil, err
		}
		if _, err := repo.Commit(commit); errors.Is(err, errMissing) || errors.Is(err, errKind) {
			return nil, fmt.Errorf("commit %s is not in the fetched history of branch %s of %s: %w", commit, r.Branch, r.URL, access.ErrNotFound)
		}
		out.Commit = commit
	}
	out.Files, err = repo.Edit(out.Commit, out.Directory, edits)
	switch _, in := inPlace(err); {
	case in:
		return nil, errcode.Wrap(CodeRequest, err)
	case err == nil:
		return out, nil
	}
	if _, coded := errcode.CodeOf(err); coded {
		return nil, err
	}
	return nil, errcode.Errorf(CodeFetch, "read commit %s of %s: %w", out.Commit, r.URL, err)
}

// checkCommitID checks a commit ID a request names.
func checkCommitID(id string) error {
	if len(id) != 40 || strings.ContainsFunc(id, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') }) {
		return refused("%q is not a commit ID: 40 lower-case hexadecimal digits", id)
	}
	return nil
}

// bundleOf returns an Environment, the tracked branch its Bundle is on and
// a Bundle that names it.
func (c *Controller) bundleOf(environment string) (env fleet.Environment, r config.Repository, repo *Repo, out *Bundle, err error) {
	found := false
	if err := view(c.o.Store, func(v controlstore.View) (err error) {
		env, _, found, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, environment)
		return err
	}); err != nil {
		return env, r, nil, nil, err
	}
	if !found {
		return env, r, nil, nil, fmt.Errorf("Environment %s: %w", environment, access.ErrNotFound)
	}
	r, directory, ok := c.o.Config().BundleOf(environment)
	if !ok {
		return env, r, nil, nil, refused("Environment %s is not built from a Git source", environment)
	}
	repo, now, _ := c.stateOf(r)
	if now.tip == "" {
		why := now.failure
		if why == "" {
			why = "the first fetch is under way"
		}
		return env, r, nil, nil, errcode.Errorf(CodeFetch, "branch %s of %s has not been fetched yet: %s", r.Branch, r.URL, why)
	}
	return env, r, repo, &Bundle{URL: r.URL, Branch: r.Branch, Directory: directory, Tip: now.tip}, nil
}

// List returns the regular files of the Bundle's directory by path, and
// whether MaxFiles cut the list short.
func (b *Bundle) List() (files []File, truncated bool, err error) {
	err = fs.WalkDir(b.Files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if len(files) == MaxFiles {
			truncated = true
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files = append(files, File{Path: p, Bytes: info.Size()})
		return nil
	})
	if err != nil {
		return nil, false, errcode.Errorf(CodeFetch, "read commit %s of %s: %w", b.Commit, b.URL, err)
	}
	return files, truncated, nil
}

// File returns the content of one file of the Bundle's directory. A path
// that names none is access.ErrNotFound, and a file the configuration loader
// would refuse for its size RZ-CP-025.
func (b *Bundle) File(name string) ([]byte, error) {
	if err := CheckEditPath(name); err != nil {
		return nil, err
	}
	info, err := fs.Stat(b.Files, name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular():
		return nil, fmt.Errorf("commit %s holds no file %s in %s/: %w", b.Commit, name, b.Directory, access.ErrNotFound)
	case err == nil && info.Size() > loader.DefaultMaxSourceBytes:
		return nil, refused("%s holds more than %d bytes", name, loader.DefaultMaxSourceBytes)
	}
	var data []byte
	if err == nil {
		data, err = fs.ReadFile(b.Files, name)
	}
	if err != nil {
		return nil, errcode.Errorf(CodeFetch, "read commit %s of %s: %w", b.Commit, b.URL, err)
	}
	return data, nil
}

// Submission is an edit the Bundle editor submits.
type Submission struct {
	Environment string
	// Base is the commit the edit was made on, and Message the commit
	// message.
	Base    string
	Files   []EditedFile
	Message string
	// User is who submits it, and By that user in the audit log.
	User string
	By   builder.By
}

// Submit commits an edit on the newest commit of the Environment's tracked
// branch, the user as its author, and pushes it to a branch of its own
// (docs/architecture/04-control-plane-and-gitops.md "Ruralz Console
// write-back and other sources"). It reaches Nodes only once somebody merges
// it. The commit and its audit entry are recorded before the push, so
// whoever merges it, its author is known by then.
//
// The error is as Bundle's; a file that changed since Base and a push that
// failed are RZ-CP-012, which is audited too. After such a change the branch
// is fetched at once.
func (c *Controller) Submit(ctx context.Context, s Submission) (fleet.WriteBack, error) {
	_, r, repo, at, err := c.bundleOf(s.Environment)
	if err != nil {
		return fleet.WriteBack{}, err
	}
	if err := checkCommitID(s.Base); err != nil {
		return fleet.WriteBack{}, err
	}
	now := c.o.Clock.Now().UTC()
	id, err := ulid.New(now, nil)
	if err != nil {
		return fleet.WriteBack{}, fmt.Errorf("gitops: name the branch: %w", err)
	}
	w := fleet.WriteBack{
		URL: r.URL, Branch: "ruralz/" + s.Environment + "/" + strings.ToLower(id.String()), Environment: s.Environment, User: s.User, At: now,
	}
	recorded := false
	_, _, err = repo.Propose(ctx, Draft{
		Base: s.Base, Directory: at.Directory, Files: s.Files, Branch: w.Branch, Message: s.Message,
		Author: identity(s.User, s.User, now), Committer: identity("Ruralz Control", "control", now),
	}, func(commit, tip string) error {
		w.Commit, w.Base = commit, tip
		if err := c.record(ctx, s, w); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if err == nil {
		c.log.InfoContext(ctx, "write-back pushed", slog.String(catalog.KeyEnvironment, s.Environment), slog.String(catalog.KeyRepository, w.URL),
			slog.String(catalog.KeyBranch, w.Branch), slog.String(catalog.KeyCommit, w.Commit))
		return w, nil
	}
	code, _ := errcode.CodeOf(err)
	if !recorded && code != CodeWriteBack && code != CodeFetch {
		return fleet.WriteBack{}, err
	}
	if !recorded && code == CodeWriteBack {
		// The branch has moved, which its next poll would find late: the
		// editor reads the commit the edit conflicts with.
		c.kick(r.URL)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if failed := c.failed(ctx, s, w, recorded, code); failed != nil {
		c.log.WarnContext(ctx, "a failed write-back is not in the audit log", slog.String(catalog.KeyBranch, w.Branch), slog.String(catalog.KeyError, failed.Error()))
	}
	return fleet.WriteBack{}, err
}

// identity returns an author or committer of a write-back. A user known by
// an email address keeps it.
func identity(name, email string, at time.Time) gitsig.Identity {
	if !strings.Contains(email, "@") {
		email += "@" + mailDomain
	}
	return gitsig.Identity{Name: name, Email: email, Time: at}
}

// record records a write-back that is about to be pushed, with its audit
// entry.
func (c *Controller) record(ctx context.Context, s Submission, w fleet.WriteBack) error {
	var ops []controlstore.Op
	if err := view(c.o.Store, func(v controlstore.View) (err error) {
		ops, err = fleet.StaleWriteBacks(v)
		return err
	}); err != nil {
		return err
	}
	put, err := fleet.Put(fleet.BucketWriteBacks, w.Commit, w, controlstore.Cond{})
	if err != nil {
		return err
	}
	entry, err := c.submitted(s, "commit "+w.Commit+" on branch "+w.Branch+" of "+w.URL+" for Environment "+w.Environment, audit.ResultSuccess)
	if err != nil {
		return err
	}
	if _, err := c.o.Store.Propose(ctx, controlstore.Proposal{Ops: append(ops, put, entry)}); err != nil {
		return fmt.Errorf("gitops: record the write-back: %w", err)
	}
	return nil
}

// failed audits a write-back that did not reach its branch and forgets the
// commit when it was recorded.
func (c *Controller) failed(ctx context.Context, s Submission, w fleet.WriteBack, recorded bool, code string) error {
	target := "branch " + w.Branch + " of " + w.URL + " for Environment " + w.Environment
	var ops []controlstore.Op
	if recorded {
		target = "commit " + w.Commit + " on " + target
		ops = append(ops, controlstore.Delete{Bucket: fleet.BucketWriteBacks, Key: w.Commit})
	}
	if code != "" {
		target += ": " + code
	}
	entry, err := c.submitted(s, target, audit.ResultFailure)
	if err != nil {
		return err
	}
	_, err = c.o.Store.Propose(ctx, controlstore.Proposal{Ops: append(ops, entry)})
	return err
}

// submitted returns the writeback.submitted audit entry of s.
func (c *Controller) submitted(s Submission, target, result string) (controlstore.Op, error) {
	e, err := audit.Entry{
		Time: c.o.Clock.Now(), Actor: s.By.Actor, Role: s.By.Role, Source: s.By.Address, Action: audit.ActionWritebackSubmitted, Target: target, Result: result,
	}.Encode()
	return controlstore.AppendAudit{Entries: [][]byte{e}}, err
}
