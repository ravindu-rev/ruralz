// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package nodedir

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Lock is the held data-directory lock: an exclusive BSD flock on the
// lock file, taken with TryLock and kept until Release. Only a Lock
// writes holder.json, admin.json and files under the data directory, and
// never after Release, which the Drain calls at its start. The owner keeps the Lock
// reachable for the process lifetime: a collected Lock closes its file,
// which drops the lock. Methods are safe for concurrent use.
type Lock struct {
	dir *Dir

	mu          sync.Mutex
	f           *os.File // nil after Release
	wroteHolder bool
}

// TryLock takes the lock without blocking. It returns ErrLocked when
// another open file description holds it, in this process or another (a
// starting ruralzd then enters handover on Linux or exits 1), and an
// error matching errors.ErrUnsupported on platforms without flock. The
// admin.json of a holder that crashed is removed: nothing of it listens
// there any more.
func (d *Dir) TryLock() (*Lock, error) {
	f, err := lockFile(d.LockPath())
	if err != nil {
		return nil, err
	}
	if err := d.removeAdmin(); err != nil {
		return nil, errors.Join(err, unlockFile(f))
	}
	return &Lock{dir: d, f: f}, nil
}

// TryLockFile takes the lock that TryLock takes, on the file path, which it
// creates when it is missing, for a data directory of another kind: that of a
// Ruralz Control replica. It returns ErrLocked when another open file
// description holds it, and an error matching errors.ErrUnsupported on
// platforms without flock. The returned function drops the lock, as the end
// of the process does.
func TryLockFile(path string) (release func(), err error) {
	f, err := lockFile(path)
	if err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() { _ = unlockFile(f) }), nil
}

// Dir returns the locked data directory.
func (l *Lock) Dir() *Dir { return l.dir }

// Held reports whether Release has not been called yet.
func (l *Lock) Held() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f != nil
}

// Release removes admin.json, and holder.json when this Lock wrote it, then
// drops the lock and closes the lock file. It waits for an in-flight write
// and makes every later write fail with ErrReleased. It is idempotent.
func (l *Lock) Release() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	// Both records are removed while still locked, so this can never delete
	// those a successor writes after taking the lock.
	var errs []error
	if err := l.dir.removeAdmin(); err != nil {
		errs = append(errs, err)
	}
	if l.wroteHolder {
		if err := os.Remove(l.dir.HolderPath()); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: a fixed name under the data directory.
			errs = append(errs, fmt.Errorf("nodedir: %w", err))
		}
	}
	if err := unlockFile(l.f); err != nil {
		errs = append(errs, err)
	}
	l.f = nil
	return errors.Join(errs...)
}

// WriteHolder atomically writes holder.json. An empty Format is set to
// HolderFormat; the record must then pass Holder.Validate.
func (l *Lock) WriteHolder(h Holder) error {
	if h.Format == "" {
		h.Format = HolderFormat
	}
	data, err := h.Encode()
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	if err := WriteFileAtomic(l.dir.root, HolderFile, data, FilePerm); err != nil {
		return err
	}
	l.wroteHolder = true
	return nil
}

// WriteAdmin atomically writes admin.json. The holder calls it once its admin
// API listens at a's addresses, and before it leaves those of the record
// before. An empty Format is set to AdminFormat; the record must then pass
// Admin.Validate. When a cannot be written, the record before is removed, so
// none is left that names an address the holder leaves.
func (l *Lock) WriteAdmin(a Admin) error {
	if a.Format == "" {
		a.Format = AdminFormat
	}
	data, err := a.Encode()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	if err == nil {
		err = WriteFileAtomic(l.dir.root, AdminFile, data, FilePerm)
	}
	if err != nil {
		return errors.Join(err, l.dir.removeAdmin())
	}
	return nil
}

// removeAdmin removes admin.json, if there is one; its caller holds the lock.
func (d *Dir) removeAdmin() error {
	if err := os.Remove(d.AdminPath()); err != nil && !errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: a fixed name under the data directory.
		return fmt.Errorf("nodedir: %w", err)
	}
	return nil
}

// WriteFile atomically replaces rel, a slash-separated path under the data
// directory whose parent exists (for example "lkg/lkg.json"), with data
// and mode FilePerm. The lock, holder.json, admin.json and node-id are
// refused; they have their own methods.
func (l *Lock) WriteFile(rel string, data []byte) error {
	path, err := l.dir.writablePath(rel)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	return WriteFileAtomic(filepath.Dir(path), filepath.Base(path), data, FilePerm)
}

// AppendFile writes data into the existing file rel after its first off
// bytes, cuts off whatever stood behind them, such as the torn end of an
// append a crash interrupted, and fsyncs it, under the restrictions of
// WriteFile. A missing file matches fs.ErrNotExist, and one shorter than
// off ErrShortFile; neither is written. After any other error the caller
// cannot tell how much of data the file holds; the next append at the same
// off repairs it.
func (l *Lock) AppendFile(rel string, off int64, data []byte) error {
	path, err := l.dir.writablePath(rel)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	f, err := openForWrite(path)
	if err != nil {
		return fmt.Errorf("nodedir: %w", err)
	}
	err = appendAt(f, path, off, data)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("nodedir: %w", cerr)
	}
	return err
}

// appendAt cuts f to off bytes, writes data there and fsyncs it.
func appendAt(f *os.File, path string, off int64, data []byte) error {
	if err := checkRegular(f, path); err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("nodedir: %w", err)
	}
	if fi.Size() < off {
		return fmt.Errorf("%w: %s holds %d bytes, not %d", ErrShortFile, path, fi.Size(), off)
	}
	if err := f.Truncate(off); err != nil {
		return fmt.Errorf("nodedir: %w", err)
	}
	if _, err := f.WriteAt(data, off); err != nil {
		return fmt.Errorf("nodedir: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("nodedir: %w", err)
	}
	return nil
}

// RewriteFile atomically replaces rel with what write writes, as WriteFile
// does with content that need not fit in memory. When write fails, rel
// keeps its content.
func (l *Lock) RewriteFile(rel string, write func(io.Writer) error) error {
	path, err := l.dir.writablePath(rel)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	return replaceFile(filepath.Dir(path), filepath.Base(path), FilePerm, write)
}

// ReplaceNodeID atomically replaces identity/node-id with id: a
// Control-mode Node that enrolls again takes a new node.id
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS"). Nothing else rewrites node.id.
func (l *Lock) ReplaceNodeID(id ulid.ULID) error {
	data, _ := id.AppendText(make([]byte, 0, ulid.EncodedLen+1))
	data = append(data, '\n')
	path := l.dir.NodeIDPath()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	return WriteFileAtomic(filepath.Dir(path), filepath.Base(path), data, FilePerm)
}

// Remove deletes rel, a slash-separated path under the data directory,
// with the same restrictions as WriteFile. A missing file is not an
// error.
func (l *Lock) Remove(rel string) error {
	path, err := l.dir.writablePath(rel)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return ErrReleased
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("nodedir: %w", err)
	}
	return nil
}

// writablePath resolves rel for the write methods and Remove.
func (d *Dir) writablePath(rel string) (string, error) {
	path, err := d.localPath(rel)
	if err != nil {
		return "", err
	}
	if path == d.LockPath() || path == d.HolderPath() || path == d.AdminPath() || path == d.NodeIDPath() {
		return "", fmt.Errorf("%w: %q is managed by nodedir", ErrBadName, rel)
	}
	return path, nil
}
