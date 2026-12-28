// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
)

// ignoreFile is the per-directory ignore file the loader reads although
// its name starts with a dot.
const ignoreFile = ".ruralzignore"

// fileState is what a poll compares of one file or directory: an entry
// whose name, size, mode or modification time changes is a change, as for
// the Node's own watcher.
type fileState struct {
	size int64
	mode fs.FileMode
	mod  time.Time
	// err marks an entry that could not be read, such as a file that
	// disappeared.
	err bool
}

// snapshot is the state of every source ruralz dev run watches.
type snapshot struct {
	// files are the entries of DIR and the files that flags name, by path.
	files map[string]fileState
	// pinned are the pinned files that a render looked for, by the path
	// their pins name: a load finds one that DIR's entries leave out, below
	// a name that starts with a dot or beside a one-file Bundle.
	pinned map[string]fileState
}

// equal reports whether s and o describe the same sources.
func (s snapshot) equal(o snapshot) bool {
	return maps.Equal(s.files, o.files) && maps.Equal(s.pinned, o.pinned)
}

// snapshot reads the state of the sources: every entry under DIR, or DIR
// alone when it is a file, its overlays and .ruralzignore files included
// but the other entries whose name starts with a dot, which the loader
// never reads as configuration; the pinned files that the newest render
// looked for; the --environments file; the --secret-overrides file and every
// file it names.
func (r *runner) snapshot(ctx context.Context) snapshot {
	files := map[string]fileState{}
	walkSource(files, r.src)
	if r.environments != "" {
		statInto(files, r.environments)
	}
	if r.overrides != "" {
		for _, f := range launch.OverrideFiles(ctx, r.overrides) {
			statInto(files, f)
		}
	}
	looked := make([]string, 0, len(r.last.pinned))
	for file := range r.last.pinned {
		looked = append(looked, file)
	}
	return snapshot{files: files, pinned: pinnedStates(loader.Look(loader.Source{Path: r.src}, looked))}
}

// render renders the sources. The pinned files that the render looked for
// become those of the last snapshot, as it found them, so that one that
// changes or appears from then on is a change of the sources, and that the
// sources pin another one is none. A render that came to look for none keeps
// those of the one before.
func (r *runner) render(ctx context.Context) (*launch.Render, error) {
	rend, err := r.renderer.Render(ctx)
	if looked, ok := r.renderer.Looked(); ok {
		r.last.pinned = pinnedStates(looked)
	}
	return rend, err
}

// pinnedStates returns the compared states of pinned files, by path.
func pinnedStates(looked []loader.Looked) map[string]fileState {
	out := make(map[string]fileState, len(looked))
	for _, l := range looked {
		if l.Info == nil {
			out[l.Path] = fileState{err: true}
			continue
		}
		out[l.Path] = stateOf(l.Info)
	}
	return out
}

// walkSource records src: a directory's entries, or the file itself.
func walkSource(s map[string]fileState, src string) {
	fi, err := os.Stat(src)
	if err != nil || !fi.IsDir() {
		statInto(s, src)
		return
	}
	_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if d != nil && p != src && strings.HasPrefix(d.Name(), ".") && d.Name() != ignoreFile {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		s[p] = entryState(d, walkErr)
		return nil
	})
}

// entryState returns the compared state of a walked entry; an entry the
// walk or its stat could not read is marked so, which a later poll that
// reads it sees as a change.
func entryState(d fs.DirEntry, walkErr error) fileState {
	if walkErr != nil || d == nil {
		return fileState{err: true}
	}
	info, err := d.Info()
	if err != nil {
		return fileState{err: true}
	}
	return stateOf(info)
}

// statInto records the state of one file.
func statInto(s map[string]fileState, p string) {
	fi, err := os.Stat(p)
	if err != nil {
		s[p] = fileState{err: true}
		return
	}
	s[p] = stateOf(fi)
}

// stateOf returns the compared state of fi; a directory's size is left
// out, as it says nothing of its entries.
func stateOf(fi fs.FileInfo) fileState {
	st := fileState{mode: fi.Mode(), mod: fi.ModTime()}
	if !fi.IsDir() {
		st.size = fi.Size()
	}
	return st
}
