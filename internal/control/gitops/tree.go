// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
)

// maxTreeEntries bounds the entries of the directories one Tree reads
// (target).
const maxTreeEntries = 1_000_000

// Tree is one directory of a commit as a read-only file system. It reads
// Git objects, not a checkout: a symbolic link is an entry of type symlink
// without a target and a submodule a directory that holds .git, so the
// configuration loader refuses both (RZ-CFG-001) as it does in a checkout
// on disk. Files read from the repository when they are read here. A Tree
// is safe for concurrent use.
type Tree struct {
	repo *Repo
	// edited holds the objects of an edit, which the repository does not;
	// nil for a commit's own tree. Nothing writes it once a Tree has it.
	edited *memory.Storage
	root   plumbing.Hash

	mu      sync.Mutex
	dirs    map[plumbing.Hash][]entry
	entries int
}

// entry is one entry of a Git tree object.
type entry struct {
	name string
	mode filemode.FileMode
	hash plumbing.Hash
}

// Tree returns the directory dir of a commit, a clean slash path or "." for
// the root. A directory the commit does not hold is an empty tree, which is
// no Bundle. A link, a submodule or a file in place of the directory, or of
// one above it, is a notDirectoryError.
func (r *Repo) Tree(commit, dir string) (*Tree, error) {
	c, err := r.Commit(commit)
	if err != nil {
		return nil, err
	}
	return newTree(r, nil, plumbing.NewHash(c.Tree), dir)
}

// newTree returns the directory dir of the tree object root, whose objects
// are in edited or in the repository.
func newTree(r *Repo, edited *memory.Storage, root plumbing.Hash, dir string) (*Tree, error) {
	t := &Tree{repo: r, edited: edited, root: root, dirs: map[plumbing.Hash][]entry{}}
	if dir == "." {
		return t, nil
	}
	parts := strings.Split(dir, "/")
	for i, name := range parts {
		e, err := t.lookup(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			t.root = plumbing.ZeroHash
			return t, nil
		case err != nil:
			return nil, err
		case e.mode != filemode.Dir:
			return nil, &notDirectoryError{path: strings.Join(parts[:i+1], "/"), mode: e.mode}
		}
		t.root = e.hash
	}
	return t, nil
}

// notDirectoryError reports an entry of a commit in place of a directory.
type notDirectoryError struct {
	path string
	mode filemode.FileMode
}

// Error says what the entry is.
func (e *notDirectoryError) Error() string {
	kind := "a file"
	switch e.mode {
	case filemode.Symlink:
		kind = "a symbolic link"
	case filemode.Submodule:
		kind = "a Git submodule"
	default:
	}
	return e.path + " is " + kind + ", not a directory"
}

// inPlace returns the finding of a notDirectoryError, RZ-CFG-001 as for the
// same entry inside a Bundle, and false for any other error.
func inPlace(err error) (diag.List, bool) {
	var e *notDirectoryError
	if !errors.As(err, &e) {
		return nil, false
	}
	return diag.List{{
		Code: loader.CodeLimit, Severity: diag.SeverityError, Location: diag.Location{File: e.path}, Message: e.Error(),
		Hint: "Ruralz Control reads the directory from one Git tree, where a link or a submodule has no files; commit the directory itself",
	}}, true
}

// object returns the bytes of an object of at most limit bytes, and size its
// size.
func (t *Tree) object(kind plumbing.ObjectType, h plumbing.Hash, limit int64) ([]byte, error) {
	o := t.added(h)
	if o == nil {
		return t.repo.object(kind, h, limit)
	}
	if o.Size() > limit {
		return nil, &sizeError{size: o.Size(), limit: limit}
	}
	r, err := o.Reader()
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func (t *Tree) size(h plumbing.Hash) (int64, error) {
	if o := t.added(h); o != nil {
		return o.Size(), nil
	}
	return t.repo.size(h)
}

// added returns an object the edit made, nil for one of the repository.
func (t *Tree) added(h plumbing.Hash) plumbing.EncodedObject {
	if t.edited == nil {
		return nil
	}
	return t.edited.Objects[h]
}

// Empty reports a tree without any entry.
func (t *Tree) Empty() bool {
	entries, err := t.list(t.root)
	return err == nil && len(entries) == 0
}

// list returns the entries of the tree object h; the zero hash is the
// directory the commit does not hold.
func (t *Tree) list(h plumbing.Hash) ([]entry, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	es, ok := t.dirs[h]
	if ok || h.IsZero() {
		return es, nil
	}
	b, err := t.object(plumbing.TreeObject, h, maxTreeBytes)
	if err != nil {
		return nil, err
	}
	if es, err = parseTree(b); err != nil {
		return nil, fmt.Errorf("tree %s: %w", h, err)
	}
	if t.entries += len(es); t.entries > maxTreeEntries {
		return nil, fmt.Errorf("the directory holds more than %d entries", maxTreeEntries)
	}
	t.dirs[h] = es
	return es, nil
}

// parseTree parses a tree object: for each entry its mode in octal, a space,
// its name, a NUL byte and the 20-byte ID of its object. A name that a
// directory cannot hold makes the tree invalid.
func parseTree(b []byte) ([]entry, error) {
	var out []entry
	for len(b) > 0 {
		mode, rest, ok := bytes.Cut(b, []byte(" "))
		name, id, ok2 := bytes.Cut(rest, []byte{0})
		if !ok || !ok2 || len(id) < len(plumbing.ZeroHash) {
			return nil, errors.New("not a tree object")
		}
		m, err := filemode.New(string(mode))
		if err != nil {
			return nil, fmt.Errorf("not a tree object: mode %q", mode)
		}
		e := entry{name: string(name), mode: m}
		copy(e.hash[:], id)
		if e.name == "" || e.name == "." || e.name == ".." || strings.Contains(e.name, "/") {
			return nil, fmt.Errorf("not a tree object: name %q", name)
		}
		out = append(out, e)
		b = id[len(e.hash):]
	}
	slices.SortFunc(out, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	return out, nil
}

// lookup returns the entry at name, a clean path other than ".".
func (t *Tree) lookup(name string) (entry, error) {
	at := t.root
	parts := strings.Split(name, "/")
	for i, p := range parts {
		es, err := t.list(at)
		if err != nil {
			return entry{}, err
		}
		j, ok := slices.BinarySearchFunc(es, p, func(e entry, name string) int { return strings.Compare(e.name, name) })
		if !ok {
			return entry{}, fs.ErrNotExist
		}
		if i == len(parts)-1 {
			return es[j], nil
		}
		if es[j].mode != filemode.Dir {
			return entry{}, fs.ErrNotExist
		}
		at = es[j].hash
	}
	return entry{}, fs.ErrNotExist
}

// Open opens a file or directory of the tree.
func (t *Tree) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return t.openDir(name, t.root)
	}
	e, err := t.lookup(name)
	if errors.Is(err, fs.ErrNotExist) && path.Base(name) == ".git" {
		// A submodule's .git, which readDir lists.
		if p, perr := t.lookup(path.Dir(name)); perr == nil && p.mode == filemode.Submodule {
			return sourcetree.OpenFile(sourcetree.NewInfo(".git", 0, fs.ModeIrregular), nil), nil
		}
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	switch e.mode {
	case filemode.Dir:
		return t.openDir(name, e.hash)
	case filemode.Submodule:
		return sourcetree.OpenDir(infoOf(e, 0), []fs.DirEntry{sourcetree.NewInfo(".git", 0, fs.ModeIrregular)}), nil
	case filemode.Symlink:
		return sourcetree.OpenFile(infoOf(e, 0), nil), nil
	default:
	}
	size, err := t.size(e.hash)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return sourcetree.OpenFile(infoOf(e, size), func() ([]byte, error) {
		// A fetch took no larger object. One over the loader's limit is read
		// too: the finding about it names the first byte past the limit.
		b, err := t.object(plumbing.BlobObject, e.hash, t.repo.limits.object)
		if err != nil {
			return nil, &fs.PathError{Op: "read", Path: name, Err: err}
		}
		return b, nil
	}), nil
}

// openDir opens the tree object h, the directory name.
func (t *Tree) openDir(name string, h plumbing.Hash) (fs.File, error) {
	es, err := t.list(h)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	entries := make([]fs.DirEntry, len(es))
	for i, e := range es {
		entries[i] = dirEntry{t: t, e: e}
	}
	return sourcetree.OpenDir(sourcetree.NewInfo(path.Base(name), 0, fs.ModeDir|0o555), entries), nil
}

// infoOf returns the description of a tree entry. Git keeps no more of a
// file's mode than whether it is executable.
func infoOf(e entry, size int64) sourcetree.Info {
	mode := fs.FileMode(0o444)
	switch e.mode {
	case filemode.Dir, filemode.Submodule:
		mode = fs.ModeDir | 0o555
	case filemode.Symlink:
		mode = fs.ModeSymlink | 0o777
	case filemode.Executable:
		mode = 0o555
	default:
	}
	return sourcetree.NewInfo(e.name, size, mode)
}

// dirEntry is a directory entry that reads a file's size when it is asked.
type dirEntry struct {
	t *Tree
	e entry
}

// Name returns the base name.
func (d dirEntry) Name() string { return d.e.name }

// IsDir reports a directory, which a submodule is too.
func (d dirEntry) IsDir() bool { return d.Type().IsDir() }

// Type returns the type bits.
func (d dirEntry) Type() fs.FileMode { return infoOf(d.e, 0).Type() }

// Info returns the description with a file's size.
func (d dirEntry) Info() (fs.FileInfo, error) {
	if !d.Type().IsRegular() {
		return infoOf(d.e, 0), nil
	}
	size, err := d.t.size(d.e.hash)
	if err != nil {
		return nil, err
	}
	return infoOf(d.e, size), nil
}
