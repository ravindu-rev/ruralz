// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package backupstream

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// fill makes the files and directories names below dir; a directory ends with
// a slash.
func fill(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if name[len(name)-1] == '/' {
			if err := os.MkdirAll(path, 0o750); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCheckEmpty: a restore fills a directory that is absent or holds only the
// files it is to keep, whose names a directory does not pass for.
func TestCheckEmpty(t *testing.T) {
	for _, tc := range []struct {
		name  string
		holds []string
		empty bool
	}{
		{"nothing", nil, true},
		{"a kept file", []string{"prepared.json"}, true},
		{"another file", []string{"prepared.json", "x"}, false},
		{"a directory", []string{"raft/"}, false},
		{"a directory with the name of a kept file", []string{"prepared.json/"}, false},
	} {
		dir := t.TempDir()
		fill(t, dir, tc.holds...)
		if err := CheckEmpty(dir, []string{"prepared.json"}); (err == nil) != tc.empty {
			t.Errorf("CheckEmpty of a directory that holds %s = %v, want empty %v", tc.name, err, tc.empty)
		}
	}
	if err := CheckEmpty(filepath.Join(t.TempDir(), "absent"), nil); err != nil {
		t.Errorf("CheckEmpty of an absent directory = %v", err)
	}
	if err := CheckEmpty("", nil); err == nil {
		t.Error("CheckEmpty takes no directory at all")
	}
}

// TestClear: a restore that failed leaves the files it is to keep, and the
// directory only with those.
func TestClear(t *testing.T) {
	kept, gone := t.TempDir(), filepath.Join(t.TempDir(), "gone")
	fill(t, kept, "prepared.json", "content/sha256/ab/x", "postgres/applied.json")
	fill(t, gone, "content/sha256/ab/x", "server-id")
	for _, dir := range []string{kept, gone, filepath.Join(t.TempDir(), "absent")} {
		if err := Clear(dir, []string{"prepared.json"}); err != nil {
			t.Errorf("Clear: %v", err)
		}
	}
	entries, err := os.ReadDir(kept)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	if !slices.Equal(names, []string{"prepared.json"}) {
		t.Errorf("Clear left %q, want the kept file", names)
	}
	if _, err := os.Stat(gone); err == nil {
		t.Error("Clear left a directory with nothing to keep")
	}
}
