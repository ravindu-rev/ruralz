// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sourcetree

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"time"
)

// Info describes a file or directory that is not on disk. It is its own
// directory entry.
type Info struct {
	name string
	size int64
	mode fs.FileMode
}

// NewInfo returns the description of an entry called name.
func NewInfo(name string, size int64, mode fs.FileMode) Info {
	return Info{name: name, size: size, mode: mode}
}

// Name returns the base name.
func (i Info) Name() string { return i.name }

// Size returns the length of a regular file.
func (i Info) Size() int64 { return i.size }

// Mode returns the type and permission bits.
func (i Info) Mode() fs.FileMode { return i.mode }

// ModTime returns the zero time: a source tree keeps none.
func (i Info) ModTime() time.Time { return time.Time{} }

// IsDir reports a directory.
func (i Info) IsDir() bool { return i.mode.IsDir() }

// Sys returns nil.
func (i Info) Sys() any { return nil }

// Type returns the type bits.
func (i Info) Type() fs.FileMode { return i.mode.Type() }

// Info returns i.
func (i Info) Info() (fs.FileInfo, error) { return i, nil }

// OpenDir returns an open directory of entries, sorted by name.
func OpenDir(info Info, entries []fs.DirEntry) fs.ReadDirFile {
	return &openDir{info: info, left: entries}
}

// OpenFile returns an open file. read returns its whole content and runs
// at the first Read; a nil read is a file that cannot be read.
func OpenFile(info Info, read func() ([]byte, error)) fs.File {
	return &openFile{info: info, read: read}
}

// openDir is an open directory.
type openDir struct {
	info Info
	left []fs.DirEntry
}

func (d *openDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *openDir) Close() error               { return nil }
func (d *openDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: errors.New("is a directory")}
}

// ReadDir returns the next n entries, or all of them for n <= 0.
func (d *openDir) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 || n > len(d.left) {
		if n > 0 && len(d.left) == 0 {
			return nil, io.EOF
		}
		n = len(d.left)
	}
	out := d.left[:n:n]
	d.left = d.left[n:]
	return out, nil
}

// openFile is an open file.
type openFile struct {
	info Info
	read func() ([]byte, error)
	body *bytes.Reader
}

func (f *openFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *openFile) Close() error               { return nil }

func (f *openFile) Read(p []byte) (int, error) {
	if f.body == nil {
		if f.read == nil {
			return 0, &fs.PathError{Op: "read", Path: f.info.name, Err: fs.ErrInvalid}
		}
		b, err := f.read()
		if err != nil {
			return 0, err
		}
		f.body = bytes.NewReader(b)
	}
	return f.body.Read(p)
}
