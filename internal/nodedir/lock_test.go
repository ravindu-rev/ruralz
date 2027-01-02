// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package nodedir

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// openLocked opens a fresh data directory and takes its lock, skipping
// where flock is unsupported.
func openLocked(t *testing.T) (*Dir, *Lock) {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	lk, err := d.TryLock()
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("flock unsupported: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lk.Release() })
	return d, lk
}

// TestTryLockSameProcess: a second TryLock in the same process (a separate
// open file description) fails with ErrLocked; Release lets it succeed;
// the lock file is 0600.
func TestTryLockSameProcess(t *testing.T) {
	d, lk := openLocked(t)
	assertPerm(t, d.LockPath(), 0o600)
	if lk.Dir() != d || !lk.Held() {
		t.Fatal("Lock does not report its directory or held state")
	}
	d2, err := Open(d.Root())
	if err != nil {
		t.Fatal(err)
	}
	if l2, err := d2.TryLock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("second TryLock = %v, %v; want ErrLocked", l2, err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	l3, err := d2.TryLock()
	if err != nil {
		t.Fatalf("TryLock after Release: %v", err)
	}
	if err := l3.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestTryLockFile: a file is locked for one open file description at a time, and
// free again once the lock is dropped, which may be asked for twice.
func TestTryLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	release, err := TryLockFile(path)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("flock unsupported: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	assertPerm(t, path, 0o600)
	if _, err := TryLockFile(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLockFile of a locked file = %v, want ErrLocked", err)
	}
	release()
	release()
	again, err := TryLockFile(path)
	if err != nil {
		t.Fatalf("TryLockFile once the lock was dropped: %v", err)
	}
	again()
}

// TestNoWriteAfterRelease: the holder never writes holder.json or under
// lkg/ after releasing the lock at Drain start, and Release is idempotent.
func TestNoWriteAfterRelease(t *testing.T) {
	d, lk := openLocked(t)
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
	if lk.Held() {
		t.Fatal("Held after Release")
	}
	if err := lk.WriteHolder(goldenHolder(t)); !errors.Is(err, ErrReleased) {
		t.Errorf("WriteHolder err = %v, want ErrReleased", err)
	}
	if err := lk.WriteFile("lkg/lkg.json", []byte("{}")); !errors.Is(err, ErrReleased) {
		t.Errorf("WriteFile err = %v, want ErrReleased", err)
	}
	if err := lk.Remove("lkg/lkg.json"); !errors.Is(err, ErrReleased) {
		t.Errorf("Remove err = %v, want ErrReleased", err)
	}
	for _, p := range []string{d.HolderPath(), d.Path("lkg/lkg.json")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s written after Release", p)
		}
	}
}

// TestReleaseKeepsForeignHolder: Release removes holder.json only when
// this Lock wrote it.
func TestReleaseKeepsForeignHolder(t *testing.T) {
	d, lk := openLocked(t)
	data, err := goldenHolder(t).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.HolderPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadHolder(); err != nil {
		t.Fatalf("holder.json removed by a Lock that did not write it: %v", err)
	}
}

// TestLockWriteFile covers holder-only writes under the data directory
// (Last-Known-Good).
func TestLockWriteFile(t *testing.T) {
	d, lk := openLocked(t)
	if err := lk.WriteFile("lkg/lkg.json", []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(d.Path("lkg/lkg.json"))
	if err != nil || string(got) != `{"a":1}` {
		t.Fatalf("content = %q, %v", got, err)
	}
	assertPerm(t, d.Path("lkg/lkg.json"), 0o600)
	if err := lk.Remove("lkg/lkg.json"); err != nil {
		t.Fatal(err)
	}
	if err := lk.Remove("lkg/lkg.json"); err != nil {
		t.Fatalf("Remove of a missing file: %v", err)
	}
	for _, rel := range []string{"../escape", "/abs", "", "lock", "holder.json", "admin.json", "identity/node-id", "lkg/../lock"} {
		if err := lk.WriteFile(rel, nil); !errors.Is(err, ErrBadName) {
			t.Errorf("WriteFile(%q) err = %v, want ErrBadName", rel, err)
		}
		if err := lk.Remove(rel); !errors.Is(err, ErrBadName) {
			t.Errorf("Remove(%q) err = %v, want ErrBadName", rel, err)
		}
	}
	if err := lk.WriteFile("missing/x", nil); err == nil {
		t.Error("WriteFile into a missing directory succeeded")
	}
	if err := os.MkdirAll(d.Path("lkg/sub/x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := lk.Remove("lkg/sub"); err == nil {
		t.Error("Remove of a non-empty directory succeeded")
	}
}

// TestReplaceNodeID: a re-enrollment replaces node.id atomically through
// the held lock, and nothing replaces it once the lock is released.
func TestReplaceNodeID(t *testing.T) {
	d, lk := openLocked(t)
	gen := func(b byte) func() (ulid.ULID, error) {
		return func() (ulid.ULID, error) { return ulid.ULID{15: b}, nil }
	}
	first, err := d.NodeID(gen(1))
	if err != nil {
		t.Fatal(err)
	}
	next := ulid.ULID{15: 2}
	if err := lk.ReplaceNodeID(next); err != nil {
		t.Fatal(err)
	}
	got, err := d.NodeID(gen(3))
	if err != nil || got != next || got == first {
		t.Fatalf("NodeID() = %v, %v after ReplaceNodeID(%v)", got, err, next)
	}
	assertPerm(t, d.NodeIDPath(), 0o600)
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lk.ReplaceNodeID(first); !errors.Is(err, ErrReleased) {
		t.Errorf("ReplaceNodeID err = %v after Release, want ErrReleased", err)
	}
	if got, err := d.NodeID(gen(3)); err != nil || got != next {
		t.Errorf("NodeID() = %v, %v, want %v kept", got, err, next)
	}
}

// TestDirReadFile covers the bounded reads of files under the data
// directory.
func TestDirReadFile(t *testing.T) {
	d, lk := openLocked(t)
	if err := lk.WriteFile(IdentityFile, []byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadFile(IdentityFile, 10); err != nil || string(got) != "0123456789" {
		t.Errorf("ReadFile = %q, %v", got, err)
	}
	if _, err := d.ReadFile(IdentityFile, 9); err == nil {
		t.Error("ReadFile read a file over its limit")
	}
	if _, err := d.ReadFile(NodeCountFile, 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadFile of a missing file: %v, want fs.ErrNotExist", err)
	}
	if _, err := d.ReadFile("../escape", 10); !errors.Is(err, ErrBadName) {
		t.Errorf("ReadFile outside the data directory: %v, want ErrBadName", err)
	}
}

// TestReleaseWaitsForWrites: writes racing a Release either complete
// before it or fail with ErrReleased; none lands afterwards.
func TestReleaseWaitsForWrites(t *testing.T) {
	d, lk := openLocked(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				err := lk.WriteFile(LKGDir+"/f", []byte("x"))
				if err != nil && !errors.Is(err, ErrReleased) {
					t.Errorf("WriteFile: %v", err)
				}
			}
		})
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	fi, statErr := os.Stat(d.Path("lkg/f"))
	wg.Wait()
	fi2, statErr2 := os.Stat(d.Path("lkg/f"))
	if (statErr == nil) != (statErr2 == nil) || (statErr == nil && !os.SameFile(fi, fi2)) {
		t.Error("a write landed after Release returned")
	}
}

// TestAppendFile covers an append to a file under the data directory: it
// goes behind the bytes the caller knows and cuts the torn end of an
// earlier one, and it refuses a file that is missing, cut or not a plain
// file, a managed name and a released Lock.
func TestAppendFile(t *testing.T) {
	d, lk := openLocked(t)
	const rel = RevocationFile
	if err := lk.AppendFile(rel, 0, []byte("x")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("append to a missing file: %v, want fs.ErrNotExist", err)
	}
	if err := lk.WriteFile(rel, []byte("one\ntwo\nto")); err != nil {
		t.Fatal(err)
	}
	if err := lk.AppendFile(rel, 8, []byte("three\n")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(d.Path(rel)); err != nil || string(got) != "one\ntwo\nthree\n" {
		t.Fatalf("content = %q, %v; want the torn end cut", got, err)
	}
	assertPerm(t, d.Path(rel), 0o600)
	if err := lk.AppendFile(rel, 15, []byte("x")); !errors.Is(err, ErrShortFile) {
		t.Errorf("append behind the end: %v, want ErrShortFile", err)
	}
	if got, _ := os.ReadFile(d.Path(rel)); string(got) != "one\ntwo\nthree\n" {
		t.Errorf("a refused append changed the file to %q", got)
	}
	for _, name := range []string{"../escape", "lock", "holder.json", "admin.json", "identity/node-id"} {
		if err := lk.AppendFile(name, 0, nil); !errors.Is(err, ErrBadName) {
			t.Errorf("AppendFile(%q) err = %v, want ErrBadName", name, err)
		}
	}
	if err := lk.AppendFile("lkg", 0, nil); err == nil {
		t.Error("an append to a directory succeeded")
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lk.AppendFile(rel, 0, nil); !errors.Is(err, ErrReleased) {
		t.Errorf("append after Release: %v, want ErrReleased", err)
	}
}

// TestRewriteFile covers a replacement written piece by piece: it takes
// the old file's place at once, and a failure keeps the old one.
func TestRewriteFile(t *testing.T) {
	d, lk := openLocked(t)
	const rel = RevocationFile
	if err := lk.WriteFile(rel, []byte("old")); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("no more")
	err := lk.RewriteFile(rel, func(w io.Writer) error {
		_, _ = io.WriteString(w, "half")
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("RewriteFile = %v, want the writer's error", err)
	}
	if got, _ := os.ReadFile(d.Path(rel)); string(got) != "old" {
		t.Fatalf("a failed rewrite left %q", got)
	}
	err = lk.RewriteFile(rel, func(w io.Writer) error {
		for _, s := range []string{"new ", "content"} {
			if _, err := io.WriteString(w, s); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(d.Path(rel)); string(got) != "new content" {
		t.Fatalf("content = %q", got)
	}
	assertPerm(t, d.Path(rel), 0o600)
	entries, err := os.ReadDir(d.Root())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			t.Errorf("temporary file %s left behind", e.Name())
		}
	}
	if err := lk.RewriteFile("lock", nil); !errors.Is(err, ErrBadName) {
		t.Errorf("RewriteFile(lock) = %v, want ErrBadName", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lk.RewriteFile(rel, nil); !errors.Is(err, ErrReleased) {
		t.Errorf("rewrite after Release: %v, want ErrReleased", err)
	}
}

// TestOpenFile covers guarded reads: a plain file opens, and a missing one,
// a directory, a symbolic link and a path outside the directory do not.
func TestOpenFile(t *testing.T) {
	d, lk := openLocked(t)
	if _, err := d.OpenFile(RevocationFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v, want fs.ErrNotExist", err)
	}
	if err := lk.WriteFile(RevocationFile, []byte("content")); err != nil {
		t.Fatal(err)
	}
	f, err := d.OpenFile(RevocationFile)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	if cerr := f.Close(); err != nil || cerr != nil || string(got) != "content" {
		t.Fatalf("content = %q, %v, %v", got, err, cerr)
	}
	if _, err := d.OpenFile(LKGDir); err == nil {
		t.Error("a directory opened as a file")
	}
	if _, err := d.OpenFile("../other"); !errors.Is(err, ErrBadName) {
		t.Errorf("a path outside the directory: %v, want ErrBadName", err)
	}
	if err := os.Symlink(d.Path(RevocationFile), d.Path("link")); err != nil {
		t.Skipf("no symbolic links: %v", err)
	}
	if _, err := d.OpenFile("link"); err == nil {
		t.Error("a symbolic link was followed")
	}
	if err := lk.AppendFile("link", 0, []byte("x")); err == nil {
		t.Error("an append followed a symbolic link")
	}
}
