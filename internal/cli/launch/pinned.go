// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// pinnedMissing is what a test render says of a pin whose content its
// Revision did not verify, which the run that built the Revision reports.
const pinnedMissing = "is not beside the test render"

// besideFiles are the pinned files that stand beside the test render, each at
// the path its pin names under the test render's directory: that of a one-file
// Bundle, which is where ruralzd looks for them
// (docs/architecture/02-configuration-model.md "Content pinned by digest").
type besideFiles struct {
	dir string
	// placed maps the path of each file to the digest of its content.
	placed map[string]revision.Digest
}

// place makes files, the pinned files of the next test render, the ones that
// stand in the directory: it removes the others, then writes each whose
// content is new, so that an unchanged file keeps what a watcher compares.
func (b *besideFiles) place(files []hub.PinnedFile) error {
	want := make(map[string]bool, len(files))
	for _, f := range files {
		want[f.Path] = true
	}
	for file := range b.placed {
		if want[file] {
			continue
		}
		if err := b.remove(file); err != nil {
			return err
		}
	}
	for _, f := range files {
		if d, ok := b.placed[f.Path]; ok && d == f.Digest {
			continue
		}
		path, err := b.path(f.Path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := writeAtomic(path, f.Data); err != nil {
			return err
		}
		if b.placed == nil {
			b.placed = map[string]revision.Digest{}
		}
		b.placed[f.Path] = f.Digest
	}
	return nil
}

// remove removes the placed file, and the directories above it that hold
// nothing else.
func (b *besideFiles) remove(file string) error {
	path, err := b.path(file)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	delete(b.placed, file)
	for dir := filepath.Dir(path); dir != b.dir; dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			break
		}
	}
	return nil //nolint:nilerr // the first directory that is not empty ends the loop.
}

// path returns where file stands. A path that this system has no name for
// inside the directory is an error.
func (b *besideFiles) path(file string) (string, error) {
	local, err := filepath.Localize(file)
	if err != nil {
		return "", &os.PathError{Op: "place", Path: file, Err: err}
	}
	return filepath.Join(b.dir, local), nil
}

// misplaced returns a finding for each pin of res whose file has no place
// beside the test render: its path is the test render's own, in any case,
// since not every file system tells cases apart, or leads through it.
func misplaced(res *pipeline.Result) diag.List {
	var ds diag.List
	for _, pin := range res.Validated.Bundle.Pins() {
		file, _, ok := pin.File()
		if !ok {
			continue
		}
		if top, _, _ := strings.Cut(file, "/"); !strings.EqualFold(top, ConfigFile) {
			continue
		}
		at := pin.Resource.Source.Start
		if n, ok := pin.Resource.Tree.At(pin.Path); ok {
			at = res.Files.Location(n.Pos)
		}
		ds = append(ds, diag.Diagnostic{
			Code: hub.CodePinnedContent, Severity: diag.SeverityError, Location: at, Resource: pin.Resource.ResourceID(), Path: pin.Path,
			Message: "file " + strconv.Quote(file) + " has no place beside the test render, whose name is " + ConfigFile,
			Hint:    "pin the file at another path",
		})
	}
	return ds
}
