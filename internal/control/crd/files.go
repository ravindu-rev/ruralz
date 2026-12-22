// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
)

// Files are the files of an assembled Bundle by slash-separated path, a
// read-only fs.FS the configuration pipeline reads like a Git tree
// (loader.Source). Nobody changes them once they were handed over.
type Files map[string][]byte

// Open implements fs.FS: a file, or a directory some file's path names.
func (f Files) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if data, ok := f[name]; ok {
		return &file{Reader: bytes.NewReader(data), info: info{name: path.Base(name), size: int64(len(data))}}, nil
	}
	entries := f.entries(name)
	if len(entries) == 0 && name != "." {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &directory{info: info{name: path.Base(name), dir: true}, entries: entries}, nil
}

// entries returns what the directory name holds, by name.
func (f Files) entries(name string) []fs.DirEntry {
	prefix := name + "/"
	if name == "." {
		prefix = ""
	}
	found := map[string]info{}
	for p, data := range f {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		first, _, deeper := strings.Cut(rest, "/")
		if deeper {
			found[first] = info{name: first, dir: true}
		} else {
			found[first] = info{name: first, size: int64(len(data))}
		}
	}
	out := make([]fs.DirEntry, 0, len(found))
	for _, i := range found {
		out = append(out, i)
	}
	slices.SortFunc(out, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return out
}

// info describes a file or a directory; it is its own fs.DirEntry.
type info struct {
	name string
	size int64
	dir  bool
}

// Name implements fs.FileInfo and fs.DirEntry.
func (i info) Name() string { return i.name }

// Size implements fs.FileInfo.
func (i info) Size() int64 { return i.size }

// Mode implements fs.FileInfo: files nobody can write.
func (i info) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}

// ModTime implements fs.FileInfo: an assembled file has no time.
func (i info) ModTime() time.Time { return time.Time{} }

// IsDir implements fs.FileInfo and fs.DirEntry.
func (i info) IsDir() bool { return i.dir }

// Sys implements fs.FileInfo.
func (i info) Sys() any { return nil }

// Type implements fs.DirEntry.
func (i info) Type() fs.FileMode { return i.Mode().Type() }

// Info implements fs.DirEntry.
func (i info) Info() (fs.FileInfo, error) { return i, nil }

// String implements fmt.Stringer.
func (i info) String() string { return fs.FormatDirEntry(i) }

// file is an open file.
type file struct {
	*bytes.Reader
	info info
}

// Stat implements fs.File.
func (f *file) Stat() (fs.FileInfo, error) { return f.info, nil }

// Close implements fs.File; there is nothing to release.
func (f *file) Close() error { return nil }

// directory is an open directory.
type directory struct {
	info    info
	entries []fs.DirEntry
}

// Stat implements fs.File.
func (d *directory) Stat() (fs.FileInfo, error) { return d.info, nil }

// Close implements fs.File; there is nothing to release.
func (d *directory) Close() error { return nil }

// Read implements fs.File: a directory has no content.
func (d *directory) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: fs.ErrInvalid}
}

// ReadDir implements fs.ReadDirFile.
func (d *directory) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		out := d.entries
		d.entries = nil
		return out, nil
	}
	if len(d.entries) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(d.entries))
	out := d.entries[:n:n]
	d.entries = d.entries[n:]
	return out, nil
}
