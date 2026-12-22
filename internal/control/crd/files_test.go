// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestFilesAreAFileSystem(t *testing.T) {
	f := Files{"ruralz.yaml": []byte("kind: Gateway\n"), "routes/a.json": []byte("{}"), "routes/b.json": []byte("[]"), "routes/deep/c.json": nil}
	if err := fstest.TestFS(f, "ruralz.yaml", "routes/a.json", "routes/b.json", "routes/deep/c.json"); err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(Files{}); err != nil {
		t.Errorf("no files: %v", err)
	}
	for _, name := range []string{"overlays", "routes/a", "route"} {
		if _, err := f.Open(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(%q) = %v, want no such file", name, err)
		}
	}
	info, err := fs.Stat(f, "routes/a.json")
	if err != nil || info.Mode() != 0o444 || info.Size() != 2 || !info.ModTime().IsZero() {
		t.Errorf("Stat = %v, %v, want 2 read-only bytes without a time", info, err)
	}
}
