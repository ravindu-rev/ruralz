// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package loader

import (
	"path/filepath"
	"syscall"
	"testing"
)

// TestPinnedFIFO: a FIFO is never opened, in a Bundle directory or beside a
// one-file Bundle, where opening it would block the load until a writer
// came.
func TestPinnedFIFO(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{RootFile: gateway})
	if err := syscall.Mkfifo(filepath.Join(dir, "api.pb"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, filepath.Join(dir, RootFile)} {
		r, err := newLoader(t, Options{}).Load(t.Context(), Request{Source: Source{Path: path}})
		if err != nil {
			t.Fatal(err)
		}
		if got := describe(t, r.Pinned(), "api.pb", 64, ""); got != "api.pb is no regular file" {
			t.Errorf("a FIFO at %s: %q", path, got)
		}
	}
}
