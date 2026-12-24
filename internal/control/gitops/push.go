// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

const (
	// maxMessageBytes bounds the message of a write-back commit (target).
	maxMessageBytes = 16 << 10
	// arrivedTimeout bounds asking for the branch of a push without an
	// answer (target).
	arrivedTimeout = 10 * time.Second
)

// ErrNoEffect reports a write-back whose files are what the branch holds
// already.
var ErrNoEffect = errors.New("the edit changes no file")

// refused is an edit that cannot be made as it was asked for, RZ-CP-025.
func refused(format string, args ...any) error { return errcode.Errorf(CodeRequest, format, args...) }

// EditedFile is one file of a Draft: its new content, or its removal.
type EditedFile struct {
	// Path is slash-separated and relative to the Draft's directory.
	Path   string
	Data   []byte
	Delete bool
}

// Draft is a write-back: an edit of files below one directory, made on the
// commit Base of the tracked branch.
type Draft struct {
	Base      string
	Directory string
	Files     []EditedFile
	// Branch is the branch to create on the repository's server.
	Branch            string
	Author, Committer gitsig.Identity
	Message           string
}

// CheckEditPath checks the path of an edited file: clean, slash-separated,
// below the directory and outside .git. A refused path is RZ-CP-025.
func CheckEditPath(p string) error {
	switch {
	case !fs.ValidPath(p) || p == "." || !utf8.ValidString(p) || strings.ContainsFunc(p, unicode.IsControl) || strings.Contains(p, `\`):
		return refused("%q is not the path of a file of the Bundle", p)
	case slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return strings.EqualFold(s, ".git") }):
		return refused("%q is a path of Git's own", p)
	}
	return nil
}

// Edit returns the directory of a commit with an edit applied to it, as the
// commit Propose makes of the same edit holds it; nothing is written. An
// edit that cannot be made is RZ-CP-025.
func (r *Repo) Edit(commit, directory string, files []EditedFile) (*Tree, error) {
	c, err := r.Commit(commit)
	if err != nil {
		return nil, err
	}
	objects, root, err := r.edit(plumbing.NewHash(c.Tree), directory, files)
	if err != nil {
		return nil, err
	}
	return newTree(r, objects, root, directory)
}

// Propose commits a Draft on the tip of the tracked branch and pushes the
// commit to a new branch, which reaches Nodes only once it is merged. Before
// the push it calls record with the commit's ID and that of the tip it is
// based on, so the commit is known before anyone can merge it; an error of
// record ends the write-back. Propose returns the same IDs, also when only
// the push failed.
//
// When the tracked branch has moved past Base and changed a file the Draft
// edits, the write-back conflicts, and nothing is pushed. A failed fetch
// matches RZ-CP-011, a conflict or a refused push RZ-CP-012, and an edit
// that cannot be made RZ-CP-025.
func (r *Repo) Propose(ctx context.Context, d Draft, record func(commit, tip string) error) (commit, tip string, err error) {
	if tip, err = r.Fetch(ctx, nil); err != nil {
		return "", "", err
	}
	objects, id, err := r.build(d, tip)
	if err != nil {
		return "", "", err
	}
	if err := record(id.String(), tip); err != nil {
		return "", "", err
	}
	r.fetching.Lock()
	defer r.fetching.Unlock()
	ctx, cancel := context.WithTimeoutCause(ctx, FetchTimeout, fmt.Errorf("no answer within %s", FetchTimeout))
	defer cancel()
	if err := r.push(ctx, d.Branch, id, objects); err != nil {
		return id.String(), tip, errcode.Errorf(CodeWriteBack, "push branch %s to %s: %w", d.Branch, r.r.URL, err)
	}
	return id.String(), tip, nil
}

// push sends the objects of a commit and creates branch at it. A push that
// the server did not report on, because its answer was lost, was empty or
// left the branch out, has succeeded when the server has the branch at commit.
func (r *Repo) push(ctx context.Context, branch string, commit plumbing.Hash, objects *memory.Storage) error {
	name := plumbing.NewBranchReferenceName(branch)
	var err error
	for range maxSessions {
		var answered bool
		if answered, err = r.send(ctx, name, commit, objects); err == nil || answered {
			return err
		}
		if r.arrived(ctx, name, commit) {
			return nil
		}
		if !errors.Is(err, errHungUp) {
			return err
		}
	}
	return err
}

// arrived reports whether the server has a branch at commit. It asks also
// when ctx ended during the push: what the audit log says of the push does
// not depend on when its client went away.
func (r *Repo) arrived(ctx context.Context, name plumbing.ReferenceName, commit plumbing.Hash) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), arrivedTimeout)
	defer cancel()
	at, err := r.branch(ctx, name)
	return err == nil && at == commit
}

// branch returns the commit the server has a branch at, the zero hash
// without the branch.
func (r *Repo) branch(ctx context.Context, name plumbing.ReferenceName) (plumbing.Hash, error) {
	l, err := dial(ctx, r.r, r.proxy, maxRefsBytes)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer l.close()
	s, refs, err := l.upload(ctx)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer func() { _ = s.Close() }()
	return refs.References[name.String()], nil
}

// send pushes in one session. answered is false when the request went out
// and nothing tells what the server made of it.
func (r *Repo) send(ctx context.Context, name plumbing.ReferenceName, commit plumbing.Hash, objects *memory.Storage) (answered bool, err error) {
	l, err := dial(ctx, r.r, r.proxy, maxRefsBytes)
	if err != nil {
		return true, err
	}
	defer l.close()
	s, refs, err := l.receive(ctx)
	if err != nil {
		return true, err
	}
	defer func() { _ = s.Close() }()
	if at, ok := refs.References[name.String()]; ok {
		if at == commit {
			// An earlier session's push got through after all.
			return true, nil
		}
		return true, errors.New("the branch exists")
	}
	var hashes []plumbing.Hash
	for h := range objects.Objects {
		hashes = append(hashes, h)
	}
	slices.SortFunc(hashes, func(a, b plumbing.Hash) int { return bytes.Compare(a[:], b[:]) })
	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, objects, false).Encode(hashes, 0); err != nil {
		return true, err
	}
	req := packp.NewReferenceUpdateRequestFromCapabilities(refs.Capabilities)
	req.Commands = []*packp.Command{{Name: name, New: commit}}
	req.Packfile = io.NopCloser(&pack)
	report, err := s.ReceivePack(ctx, req)
	switch {
	case report != nil && report.Error() != nil:
		return true, l.fail(ctx, err)
	case report != nil && slices.ContainsFunc(report.CommandStatuses, func(c *packp.CommandStatus) bool { return c.ReferenceName == name }):
		return true, nil
	case ctx.Err() == nil && (err == nil || l.hungUp(err)):
		// go-git returns no error for an answer that is empty or tells
		// nothing of the branch.
		return false, errHungUp
	}
	return false, l.fail(ctx, err)
}

// build makes the objects of a Draft's commit on tip.
func (r *Repo) build(d Draft, tip string) (*memory.Storage, plumbing.Hash, error) {
	if err := r.conflicts(d, tip); err != nil {
		return nil, plumbing.ZeroHash, err
	}
	parent, err := r.Commit(tip)
	if err != nil {
		return nil, plumbing.ZeroHash, err
	}
	objects, tree, err := r.edit(plumbing.NewHash(parent.Tree), d.Directory, d.Files)
	if err != nil {
		return nil, plumbing.ZeroHash, err
	}
	if tree.String() == parent.Tree {
		return nil, plumbing.ZeroHash, errcode.Wrap(CodeRequest, ErrNoEffect)
	}
	raw, err := commitObject(tree, tip, d)
	if err != nil {
		return nil, plumbing.ZeroHash, err
	}
	id, err := add(objects, plumbing.CommitObject, raw)
	return objects, id, err
}

// edit applies an edit of files below directory to the tree root, and
// returns the new root with the objects made for it.
func (r *Repo) edit(root plumbing.Hash, directory string, files []EditedFile) (*memory.Storage, plumbing.Hash, error) {
	b := &treeBuilder{repo: r, objects: memory.NewStorage()}
	changes := map[string]EditedFile{}
	for _, f := range files {
		if err := CheckEditPath(f.Path); err != nil {
			return nil, plumbing.ZeroHash, err
		}
		p := path.Join(directory, f.Path)
		if _, ok := changes[p]; ok {
			return nil, plumbing.ZeroHash, refused("%q is edited twice", f.Path)
		}
		changes[p] = f
	}
	if len(changes) == 0 {
		return b.objects, root, nil
	}
	tree, err := b.rewrite(root, "", changes)
	return b.objects, tree, err
}

// conflicts reports an edited file that the tracked branch changed after
// the commit the edit was made on.
func (r *Repo) conflicts(d Draft, tip string) error {
	if d.Base == tip {
		return nil
	}
	base, err := r.Tree(d.Base, d.Directory)
	if err != nil {
		return errcode.Errorf(CodeWriteBack, "branch %s has moved to %s, and the edited commit %s cannot be read any more: %w", r.r.Branch, tip, d.Base, err)
	}
	now, err := r.Tree(tip, d.Directory)
	if err != nil {
		return err
	}
	for _, f := range d.Files {
		was, err := base.lookup(f.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		is, err := now.lookup(f.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if was.hash != is.hash {
			return errcode.Errorf(CodeWriteBack, "%s changed on branch %s after commit %s, which the edit was made on", f.Path, r.r.Branch, d.Base)
		}
	}
	return nil
}

// treeBuilder makes the trees and blobs of a commit.
type treeBuilder struct {
	repo    *Repo
	objects *memory.Storage
}

// add stores an object and returns its ID.
func add(objects *memory.Storage, kind plumbing.ObjectType, data []byte) (plumbing.Hash, error) {
	o := &plumbing.MemoryObject{}
	o.SetType(kind)
	if _, err := o.Write(data); err != nil {
		return plumbing.ZeroHash, err
	}
	return objects.SetEncodedObject(o)
}

// rewrite returns the tree h, the directory dir of the repository, with
// changes applied, keyed by their path in the repository. A directory left
// without entries is removed, as Git keeps none.
func (b *treeBuilder) rewrite(h plumbing.Hash, dir string, changes map[string]EditedFile) (plumbing.Hash, error) {
	var entries []entry
	if !h.IsZero() {
		raw, err := b.repo.object(plumbing.TreeObject, h, maxTreeBytes)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if entries, err = parseTree(raw); err != nil {
			return plumbing.ZeroHash, err
		}
	}
	find := func(name string) int { return slices.IndexFunc(entries, func(e entry) bool { return e.name == name }) }
	// Removals come first, so a file can become a directory in one edit.
	below := map[string]map[string]EditedFile{}
	for _, remove := range []bool{true, false} {
		for p, f := range changes {
			name, rest, nested := strings.Cut(strings.TrimPrefix(p, dir), "/")
			switch {
			case nested && !remove:
				if below[name] == nil {
					below[name] = map[string]EditedFile{}
				}
				below[name][dir+name+"/"+rest] = f
				continue
			case nested || f.Delete != remove:
				continue
			}
			i := find(name)
			if i >= 0 && (!entries[i].mode.IsFile() || entries[i].mode == filemode.Symlink) {
				return plumbing.ZeroHash, refused("%s%s is not a regular file", dir, name)
			}
			if f.Delete {
				if i >= 0 {
					entries = slices.Delete(entries, i, i+1)
				}
				continue
			}
			blob, err := add(b.objects, plumbing.BlobObject, f.Data)
			if err != nil {
				return plumbing.ZeroHash, err
			}
			if i >= 0 {
				entries[i].hash = blob
			} else {
				entries = append(entries, entry{name: name, mode: filemode.Regular, hash: blob})
			}
		}
	}
	for name, sub := range below {
		i := find(name)
		var old plumbing.Hash
		if i >= 0 {
			if entries[i].mode != filemode.Dir {
				return plumbing.ZeroHash, refused("%s%s is not a directory", dir, name)
			}
			old = entries[i].hash
		}
		tree, err := b.rewrite(old, dir+name+"/", sub)
		switch {
		case err != nil:
			return plumbing.ZeroHash, err
		case tree.IsZero() && i >= 0:
			entries = slices.Delete(entries, i, i+1)
		case tree.IsZero():
		case i >= 0:
			entries[i].hash = tree
		default:
			entries = append(entries, entry{name: name, mode: filemode.Dir, hash: tree})
		}
	}
	if len(entries) == 0 && dir != "" {
		return plumbing.ZeroHash, nil
	}
	return add(b.objects, plumbing.TreeObject, encodeTree(entries))
}

// encodeTree encodes a tree object, its entries in Git's order: by name, a
// directory's as though it ended in a slash.
func encodeTree(entries []entry) []byte {
	key := func(e entry) string {
		if e.mode == filemode.Dir {
			return e.name + "/"
		}
		return e.name
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(key(a), key(b)) })
	var out bytes.Buffer
	for _, e := range entries {
		_, _ = fmt.Fprintf(&out, "%o %s\x00", uint32(e.mode), e.name)
		out.Write(e.hash[:])
	}
	return out.Bytes()
}

// commitObject encodes the commit of a Draft: its tree on the parent tip.
func commitObject(tree plumbing.Hash, tip string, d Draft) ([]byte, error) {
	message := strings.TrimSpace(strings.ReplaceAll(d.Message, "\r\n", "\n"))
	switch {
	case message == "":
		return nil, refused("a write-back needs a message")
	case len(message) > maxMessageBytes:
		return nil, refused("the message holds more than %d bytes", maxMessageBytes)
	case !utf8.ValidString(message) || strings.ContainsFunc(message, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }):
		return nil, refused("the message holds a control character or is not UTF-8")
	}
	var b bytes.Buffer
	_, _ = fmt.Fprintf(&b, "tree %s\nparent %s\n", tree, tip)
	for _, who := range []struct {
		role string
		id   gitsig.Identity
	}{{"author", d.Author}, {"committer", d.Committer}} {
		_, _ = fmt.Fprintf(&b, "%s %s <%s> %d +0000\n", who.role, who.id.Name, who.id.Email, who.id.Time.Unix())
	}
	_, _ = fmt.Fprintf(&b, "\n%s\n", message)
	if _, err := gitsig.ParseCommit(b.Bytes()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
