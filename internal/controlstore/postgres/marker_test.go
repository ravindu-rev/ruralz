// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// TestMarker: the marker of a data directory survives a restart, an empty
// directory has none, and a damaged one is an error that names the file.
func TestMarker(t *testing.T) {
	dir := t.TempDir()
	if _, ok, err := readMarker(dir); ok || err != nil {
		t.Errorf("readMarker of an empty directory = %v, %v", ok, err)
	}
	if ok, err := HasMarker(dir); ok || err != nil {
		t.Errorf("HasMarker of an empty directory = %v, %v", ok, err)
	}
	want := marker{Store: "store", Index: 7, Digest: controlstore.Sum([]byte("x")), TermID: "id", Highest: 3, Process: ulid.ULID{15: 1}}
	if err := writeMarker(dir, want); err != nil {
		t.Fatal(err)
	}
	want.Format = markerFormat
	if got, ok, err := readMarker(dir); !ok || err != nil || got != want {
		t.Errorf("readMarker = %+v, %v, %v, want %+v", got, ok, err, want)
	}
	if ok, err := HasMarker(dir); !ok || err != nil {
		t.Errorf("HasMarker = %v, %v, want true", ok, err)
	}
	whole, err := os.ReadFile(filepath.Join(dir, Dir, markerFile)) //nolint:gosec // G304: a file under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	with := func(old, text string) string {
		if !strings.Contains(string(whole), old) {
			t.Fatalf("the marker %s holds no %s", whole, old)
		}
		return strings.Replace(string(whole), old, text, 1)
	}
	for name, text := range map[string]string{
		"a cut":          string(whole[:len(whole)/2]),
		"another format": with(markerFormat, "ruralz.control.applied.v2"),
		"an unknown key": with(`"index":7`, `"index":7,"more":1`),
		"no deployment":  with(`"storeId":"store"`, `"storeId":""`),
		"no process":     with(want.Process.String(), ulid.ULID{}.String()),
		"no process ID":  with(want.Process.String(), "process"),
	} {
		path := filepath.Join(dir, Dir, markerFile)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readMarker(dir); err == nil || !strings.Contains(err.Error(), markerFile) {
			t.Errorf("readMarker of a file with %s = %v, want an error that names the file", name, err)
		}
	}
}

// TestDataDirectoryInUse: a second process does not open the data directory of
// a replica that runs.
func TestDataDirectoryInUse(t *testing.T) {
	dir := t.TempDir()
	unlock, locked, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !locked {
		t.Skip("this platform has no file locks")
	}
	if _, _, err := lockDir(dir); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("lockDir of a directory in use = %v, want an error that names it", err)
	}
	unlock()
	again, _, err := lockDir(dir)
	if err != nil {
		t.Fatalf("lockDir after the replica stopped: %v", err)
	}
	again()
}
