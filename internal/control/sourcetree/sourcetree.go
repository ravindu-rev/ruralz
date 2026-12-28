// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package sourcetree holds the source files of a Bundle apart from where
// they came from, a commit, a push or an edit in Ruralz Console: in memory
// as a file system the configuration pipeline reads, and encoded as the
// source tree a recorded Revision keeps beside its content
// (docs/architecture/04-control-plane-and-gitops.md "Building and recording
// a Revision").
package sourcetree

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Format is the format identifier of an encoded Tree.
const Format = "ruralz.source.v1"

// ErrInvalid marks files that make no tree, and bytes that encode none.
var ErrInvalid = errors.New("invalid source tree")

// File is one source file. In JSON it holds its path below the Bundle's
// root and its content: text when that is UTF-8, else base64.
type File struct {
	Path string
	Data []byte
}

// fileJSON is a File's JSON form.
type fileJSON struct {
	Path   string  `json:"path"`
	Text   *string `json:"text,omitempty"`
	Base64 *string `json:"base64,omitempty"`
}

// MarshalJSON encodes f.
func (f File) MarshalJSON() ([]byte, error) { return f.appendJSON(nil) }

// UnmarshalJSON decodes f. A file has exactly one of text and base64.
func (f *File) UnmarshalJSON(b []byte) error {
	var j fileJSON
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return err
	}
	data, err := Content(j.Path, j.Text, j.Base64)
	if err != nil {
		return err
	}
	*f = File{Path: j.Path, Data: data}
	return nil
}

// Content returns the content a JSON file carries as exactly one of text
// and base64.
func Content(name string, text, encoded *string) ([]byte, error) {
	switch {
	case (text == nil) == (encoded == nil):
		return nil, fmt.Errorf("%w: file %q needs exactly one of text and base64", ErrInvalid, name)
	case text != nil:
		return []byte(*text), nil
	}
	data, err := base64.StdEncoding.DecodeString(*encoded)
	if err != nil {
		return nil, fmt.Errorf("%w: the base64 of file %q: %w", ErrInvalid, name, err)
	}
	return data, nil
}

// appendJSON appends f's RFC 8785 form.
func (f File) appendJSON(dst []byte) ([]byte, error) {
	var err error
	if utf8.Valid(f.Data) {
		dst = append(dst, `{"path":`...)
		if dst, err = jsonval.AppendString(dst, f.Path); err != nil {
			return nil, err
		}
		dst = append(dst, `,"text":`...)
		if dst, err = jsonval.AppendStringBytes(dst, f.Data); err != nil {
			return nil, err
		}
		return append(dst, '}'), nil
	}
	dst = append(dst, `{"base64":"`...)
	dst = base64.StdEncoding.AppendEncode(dst, f.Data)
	dst = append(dst, `","path":`...)
	if dst, err = jsonval.AppendString(dst, f.Path); err != nil {
		return nil, err
	}
	return append(dst, '}'), nil
}

// Tree is a Bundle's source files. It is immutable, and the file system of
// them is safe for concurrent use.
type Tree struct {
	files []File
	dirs  map[string][]fs.DirEntry
}

// New returns the tree of files, which it keeps. Every path is a clean
// slash path below the root, no two are equal, and none lies below another.
func New(files []File) (*Tree, error) {
	t := &Tree{files: slices.Clone(files), dirs: map[string][]fs.DirEntry{".": nil}}
	slices.SortFunc(t.files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	for i, f := range t.files {
		if !fs.ValidPath(f.Path) || f.Path == "." || !utf8.ValidString(f.Path) || strings.ContainsRune(f.Path, 0) {
			return nil, fmt.Errorf("%w: %q is not a clean relative path", ErrInvalid, f.Path)
		}
		if i > 0 && t.files[i-1].Path == f.Path {
			return nil, fmt.Errorf("%w: file %q is there twice", ErrInvalid, f.Path)
		}
		dir := path.Dir(f.Path)
		t.mkdir(dir)
		t.dirs[dir] = append(t.dirs[dir], NewInfo(path.Base(f.Path), int64(len(f.Data)), 0o444))
	}
	for _, f := range t.files {
		if _, ok := t.dirs[f.Path]; ok {
			return nil, fmt.Errorf("%w: %q is a file and a directory", ErrInvalid, f.Path)
		}
	}
	for _, es := range t.dirs {
		slices.SortFunc(es, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	}
	return t, nil
}

// mkdir adds the directory dir and those above it.
func (t *Tree) mkdir(dir string) {
	if _, ok := t.dirs[dir]; ok {
		return
	}
	t.dirs[dir] = nil
	up := path.Dir(dir)
	t.mkdir(up)
	t.dirs[up] = append(t.dirs[up], NewInfo(path.Base(dir), 0, fs.ModeDir|0o555))
}

// Files returns the files, sorted by path. The caller changes none of them.
func (t *Tree) Files() []File { return slices.Clone(t.files) }

// Size returns the bytes of all files together.
func (t *Tree) Size() int64 {
	n := 0
	for _, f := range t.files {
		n += len(f.Data)
	}
	return int64(n)
}

// Open opens a file or directory of the tree, which is an fs.FS.
func (t *Tree) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if es, ok := t.dirs[name]; ok {
		return OpenDir(NewInfo(path.Base(name), 0, fs.ModeDir|0o555), es), nil
	}
	i, ok := slices.BinarySearchFunc(t.files, name, func(f File, name string) int { return strings.Compare(f.Path, name) })
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	f := t.files[i]
	return OpenFile(NewInfo(path.Base(name), int64(len(f.Data)), 0o444), func() ([]byte, error) { return f.Data, nil }), nil
}

// Encode returns the tree as an RFC 8785 JSON object of Format: the files
// in path order. Equal files encode to equal bytes, so the digest of the
// encoding names the tree.
func (t *Tree) Encode() ([]byte, error) {
	out := []byte(`{"files":[`)
	for i, f := range t.files {
		if i > 0 {
			out = append(out, ',')
		}
		var err error
		if out, err = f.appendJSON(out); err != nil {
			return nil, fmt.Errorf("sourcetree: file %q: %w", f.Path, err)
		}
	}
	return append(out, `],"format":"`+Format+`"}`...), nil
}

// Decode reads an encoded tree.
func Decode(b []byte) (*Tree, error) {
	var doc struct {
		Format string `json:"format"`
		Files  []File `json:"files"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: data after the JSON object", ErrInvalid)
	}
	if doc.Format != Format {
		return nil, fmt.Errorf("%w: format %q is not %s", ErrInvalid, doc.Format, Format)
	}
	return New(doc.Files)
}

// Recorder is a file system that remembers which files were opened through
// it: the source files a run of the pipeline read, out of everything a
// directory holds. It is safe for concurrent use.
type Recorder struct {
	fsys fs.FS

	mu   sync.Mutex
	read map[string]bool
}

// Record returns a Recorder over fsys, whose files must not change.
func Record(fsys fs.FS) *Recorder { return &Recorder{fsys: fsys, read: map[string]bool{}} }

// Open opens name.
func (r *Recorder) Open(name string) (fs.File, error) {
	f, err := r.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.Mode().IsRegular() {
		r.mu.Lock()
		r.read[name] = true
		r.mu.Unlock()
	}
	return f, nil
}

// Tree returns the files opened so far with their content, less those that
// without names.
func (r *Recorder) Tree(without ...string) (*Tree, error) {
	left := make(map[string]bool, len(without))
	for _, name := range without {
		left[name] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	files := make([]File, 0, len(r.read))
	for name := range r.read {
		if left[name] {
			continue
		}
		data, err := fs.ReadFile(r.fsys, name)
		if err != nil {
			return nil, err
		}
		files = append(files, File{Path: name, Data: data})
	}
	return New(files)
}
